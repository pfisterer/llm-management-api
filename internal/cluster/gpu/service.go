package gpu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pfisterer/cloud-self-service-golib/msg"
	"github.com/pfisterer/cloud-self-service-golib/promtext"
	"github.com/pfisterer/llm-management-api/internal/cluster/research"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/platform/ttlcache"

	"go.uber.org/zap"
)

var ErrInvalidRepo = msg.Err(msg.T("Repository nicht verwendbar", "Repository not usable"))

// builds starts and watches build jobs; registry answers whether an image
// exists; servers starts JupyterHub servers. Interfaces so the service can be
// tested without the cluster.
type builds interface {
	createJob(ctx context.Context, ns string, job map[string]any) (uid string, err error)
	createSecret(ctx context.Context, ns string, secret map[string]any) error
	jobStatus(ctx context.Context, ns, name string) (jobStatus, error)
	deleteJob(ctx context.Context, ns, name string) error
	jobLog(ctx context.Context, ns, job string, tail int) (string, error)
	jobState(ctx context.Context, ns, job string) (msg.Text, *time.Time, error)
}

type images interface {
	exists(ctx context.Context, project, repo, tag string) (bool, error)
	newestBuilder(ctx context.Context) (string, error)
}

type servers interface {
	user(ctx context.Context, name string) (*hubUser, error)
	ensureUser(ctx context.Context, name string) error
	startServer(ctx context.Context, user, server string, options map[string]any) error
	stopServer(ctx context.Context, user, server string, remove bool) error
	progress(ctx context.Context, user, server string) (Progress, error)
}

type refResolver func(ctx context.Context, repoURL string, auth *workspace.Basic) (gitRefs, error)

// Service is the GPU part's logic.
type Service struct {
	cfg     Config
	store   Store
	builds  builds
	images  images
	servers servers
	refs    refResolver
	// gitAuth is a project's access to a Git host (SetGitAuth), for builds from private repositories; nil = none.
	gitAuth func(ctx context.Context, project, host string) *workspace.Basic
	pods    podLister
	k8s     kubeDoer // kernel pods (kernels.go); nil in tests without them
	log     *zap.SugaredLogger
	// kernelCheck decides whether a person may start one more GPU kernel (SetKernelCheck).
	kernelCheck func(ctx context.Context, o *KernelOwner) error
	// kernelMax is how long a GPU kernel of the owner's project may run at the latest (SetKernelMax).
	kernelMax func(ctx context.Context, o *KernelOwner) time.Duration
	// kernelScratch is the local storage in GB a GPU kernel of the owner's project may write outside the home (SetKernelScratch).
	kernelScratch func(ctx context.Context, o *KernelOwner) int
	// jobQueues are the projects' batch queues per GPU class the fleet keeps (SetJobQueues); nil = none.
	jobQueues func(ctx context.Context) ([]JobQueue, error)
	// jobs are the rows of gpu_jobs (SetJobStore); nil = no batch jobs. jobLogsPurged is when SyncJobs last forgot old output.
	jobs JobStore
	// maintenance is the global maintenance switch (maintenance.go, SetMaintenanceStore); nil = never maintenance.
	maintenance   MaintenanceStore
	jobLogsPurged time.Time
	// jobLocks serialise check and submit of a project's jobs within this process (LockProjectJobs), by slug: a chan with room for one.
	jobLocks sync.Map
	// whoami is the hub user of a token (kernels.go: the server's own token); cached in tokens.
	whoami func(ctx context.Context, token string) (string, error)
	tokens *ttlcache.Map[string, string] // hub token hash -> person (newTokenCache)
	// fleet: pools, GPU classes and node assignments (fleet.go); nil = the GPU administration is off.
	fleet    FleetStore
	fleetCfg FleetConfig
	// models: the catalogue of the gap filler models (models.go); nil = the inventory's as they are.
	models ModelStore
	// category: the measured category of a served model (alias classification); nil = none.
	category ModelCategory
	// ready is told when a project image build is ready, so the project uses it.
	ready func(ctx context.Context, e Environment) error
	// bases are the current bases of the projects' environments at their release, with their architectures (SetBases).
	bases []baseImage
	// clock is the time for the builds of several architectures (multi_arch.go); nil = time.Now.
	clock func() time.Time
	// pypi is the sessions' PyPI cache for batch jobs (pypi_cache.go, SetPyPICache); nil = none.
	pypi atomic.Pointer[pypiCache]
	// prepulled is how many images the prepull DaemonSet of an architecture holds since its last update (EnsurePrepull), for the metrics.
	prepulled sync.Map
	// gapBusy is when each node last ran a GPU pod other than a gap filler (gapfill.go: the delay before a gap filler comes back).
	gapBusy map[string]time.Time
	gapMu   sync.Mutex
	// cleanupLast is the last pass of the image cleanup in Harbor per Harbor project (image_cleanup.go: project -> *CleanupResult), for the metrics.
	cleanupLast sync.Map
	// research is the research log (research.go): told why the service ends a workspace pod and what a waiting GPU kernel was shown; nil = none.
	research *research.Recorder
	// kernelEnds counts the GPU kernels that ended by reason (kernel_ends.go), for the metrics.
	kernelEnds *promtext.CounterVec
	// credState is what this process wrote and deleted of the projects' pull and Git secrets (credentials.go).
	credState credentialState
	// files are the files pods of people's homes for their jobs' files (jobfiles.go).
	files filesPods
	// fs: sessions on the fileserver (fileserver.go); nil = projects only on JuiceFS.
	fs *fsState
	// storageBackendOf is where a project's files are (workspace.Project.Backend), for the files pods; nil = JuiceFS.
	storageBackendOf func(ctx context.Context, project string) string
	// OnClassRenamed moves what belongs to a GPU class (projects, booked usage) to its new id when a pool is renamed; nil = nothing to move.
	OnClassRenamed func(ctx context.Context, old, new string) error
}

// New connects to the GPU cluster's APIs.
func New(cfg Config, store Store, log *zap.SugaredLogger) (*Service, error) {
	k, err := newKube(cfg.KubeAPIURL, cfg.KubeToken, cfg.KubeCA)
	if err != nil {
		return nil, err
	}
	git := newGitClient()
	h := newHub(cfg.JupyterURL, cfg.JupyterAPIToken)
	s := newService(cfg, store, k, newRegistry(cfg.Registry).withPrivate(cfg.PrivateEnvsProject, cfg.PrivatePullUser, cfg.PrivatePullToken), h,
		func(ctx context.Context, u string, auth *workspace.Basic) (gitRefs, error) {
			return fetchRefs(ctx, git, u, auth)
		}, log)
	s.whoami = h.whoami
	s.pods = k
	s.k8s = k
	return s, nil
}

func newService(cfg Config, store Store, b builds, i images, s servers, r refResolver, log *zap.SugaredLogger) *Service {
	cfg.withDefaults()
	return &Service{cfg: cfg, store: store, builds: b, images: i, servers: s, refs: r, log: log, tokens: newTokenCache(), kernelEnds: newKernelEndCounter(),
		files: filesPods{addr: defaultFilesAddr, http: &http.Client{Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, ResponseHeaderTimeout: 30 * time.Second}}}}
}

// JupyterURL is shown to people with a project.
func (s *Service) JupyterURL() string { return s.cfg.JupyterURL }

var slugUnsafe = regexp.MustCompile(`[^a-z0-9]+`)

// normaliseRepo checks a repository URL: https, an allowed host, no
// credentials, at least owner/name. Returns the canonical URL and the image
// repository name (slug) in Harbor envs/ (for a private repository the project's slug goes before it, privateRepo).
func (s *Service) normaliseRepo(raw string) (string, string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", msg.Errorf("%w: nur öffentliche https-Adressen ohne Zugangsdaten", "%w: only public https addresses without credentials", ErrInvalidRepo)
	}
	host := strings.ToLower(u.Hostname())
	allowed := false
	for _, h := range s.cfg.GitHosts {
		h = strings.ToLower(h)
		// "*.dhbw.de" allows dhbw.de and every host under it.
		if domain, ok := strings.CutPrefix(h, "*."); ok {
			allowed = allowed || host == domain || strings.HasSuffix(host, "."+domain)
		} else if host == h {
			allowed = true
		}
	}
	if !allowed {
		return "", "", msg.Errorf("%w: %s ist nicht zugelassen (zugelassen: %s)", "%w: %s is not allowed (allowed: %s)", ErrInvalidRepo, host, strings.Join(s.cfg.GitHosts, ", "))
	}
	path := strings.Trim(strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git"), "/")
	if strings.Count(path, "/") < 1 {
		return "", "", msg.Errorf("%w: erwartet https://%s/<besitzer>/<name>", "%w: expected https://%s/<owner>/<name>", ErrInvalidRepo, host)
	}
	canonical := "https://" + host + "/" + path
	slug := strings.Trim(slugUnsafe.ReplaceAllString(strings.ToLower(host+"-"+path), "-"), "-")
	if len(slug) > 60 {
		slug = strings.TrimRight(slug[:60], "-")
	}
	return canonical, slug, nil
}

// create adds a project image for owner: resolve the ref, reuse the image if it exists, otherwise start a build on base.
func (s *Service) create(ctx context.Context, owner, base, gitURL, ref, name string) (Environment, error) {
	if base == "" {
		return Environment{}, msg.Errorf("%w: Projekt-Images aus Git sind hier nicht eingerichtet", "%w: project images from Git are not set up here", ErrInvalidRepo)
	}
	canonical, slug, err := s.normaliseRepo(gitURL)
	if err != nil {
		return Environment{}, err
	}
	refs, err := s.refs(ctx, canonical, nil)
	private := false
	if err != nil {
		// Not readable without login: a private repository, built with the project's access to its host into the private project.
		auth := s.repoAuth(ctx, owner, canonical)
		if auth == nil {
			return Environment{}, msg.Errorf("%w: %v (ein privates Repository braucht unter „Zugänge“ einen Zugang des Projekts für %s)", "%w: %v (a private repository needs an access of the project for %s under “Accesses”)", ErrInvalidRepo, err, hostOf(canonical))
		}
		if !s.cfg.PrivateBuilds() {
			return Environment{}, msg.Errorf("%w: Builds aus privaten Repositories sind hier nicht eingerichtet", "%w: builds from private repositories are not set up here", ErrInvalidRepo)
		}
		if refs, err = s.refs(ctx, canonical, auth); err != nil {
			return Environment{}, msg.Errorf("%w: %v (auch mit dem Zugang des Projekts für %s)", "%w: %v (also with the project's access for %s)", ErrInvalidRepo, err, hostOf(canonical))
		}
		project, _ := strings.CutPrefix(owner, "project:")
		slug, private = privateRepo(project, slug), true
	}
	commit, branch, err := refs.resolve(ref)
	if err != nil {
		return Environment{}, err
	}
	if len(commit) < 12 {
		return Environment{}, msg.Errorf("%w: Commit %q zu kurz, mindestens 12 Zeichen angeben", "%w: commit %q too short, give at least 12 characters", ErrInvalidRepo, commit)
	}
	if strings.TrimSpace(name) == "" {
		name = pathBase(canonical)
	}
	e := Environment{Owner: owner, Name: strings.TrimSpace(name), GitURL: canonical, Ref: strings.TrimSpace(ref), Branch: branch, Commit: commit, Base: base, Private: private}
	tag := projectImageTag(commit, e.Base)
	e.Image = s.imageName(e, slug, tag)
	if err := s.startBuildIfMissing(ctx, &e, slug, tag, false); err != nil {
		return Environment{}, err
	}
	return s.store.Save(ctx, e)
}

func pathBase(u string) string { return u[strings.LastIndex(u, "/")+1:] }

// hostOf is the host of a canonical repository address (https://host/owner/name).
func hostOf(canonical string) string {
	h, _, _ := strings.Cut(strings.TrimPrefix(canonical, "https://"), "/")
	return h
}

// privateRepo is the repository of a private build in the private project: the owning project's slug before the repository's, so no other project's build lands in it (and the cleanup's references stay per project).
func privateRepo(project, slug string) string { return project + "--" + slug }

// envsProjectOf is the Harbor project an environment's image is in.
func (s *Service) envsProjectOf(e Environment) string {
	if e.Private {
		return s.cfg.PrivateEnvsProject
	}
	return s.cfg.EnvsProject
}

// imageName is an environment's image: repository slug (privateRepo for a private one) and tag in its Harbor project.
func (s *Service) imageName(e Environment, slug, tag string) string {
	return fmt.Sprintf("%s/%s/%s:%s", s.cfg.Registry, s.envsProjectOf(e), slug, tag)
}

// SetGitAuth gives the service the projects' access to Git hosts (workspace.Service.CredentialFor): a repository that is not public is built with it, also when a new base rebuilds it.
func (s *Service) SetGitAuth(f func(ctx context.Context, project, host string) *workspace.Basic) {
	s.gitAuth = f
}

// repoAuth is the owning project's access to a repository's host; nil = none.
func (s *Service) repoAuth(ctx context.Context, owner, canonical string) *workspace.Basic {
	project, ok := strings.CutPrefix(owner, "project:")
	if !ok || s.gitAuth == nil {
		return nil
	}
	return s.gitAuth(ctx, project, hostOf(canonical))
}

// jobName is a Job name (at most 63 characters, no dots) for an image: the slug shortened to fit the tag, with a short hash of the whole slug when it was shortened, so two repositories (or, for private builds, two projects) that start alike never share a job.
func jobName(slug, tag string) string {
	tag = strings.ReplaceAll(tag, ".", "-")
	s := slug
	if n := 63 - len("env-") - 1 - len(tag); len(s) > min(40, n) {
		sum := sha256.Sum256([]byte(slug))
		s = strings.TrimRight(s[:min(40, n)-7], "-") + "-" + hex.EncodeToString(sum[:3])
	}
	return "env-" + s + "-" + tag
}

// startBuildIfMissing sets e.Status: ready if the image exists, else creates (or joins) the build jobs: one for an amd64 build, one per architecture and later the index for a build for several (buildPlatforms). force rebuilds even an existing image.
func (s *Service) startBuildIfMissing(ctx context.Context, e *Environment, slug, tag string, force bool) error {
	platforms := s.buildPlatforms(e.Base)
	e.Platforms = ""
	if len(platforms) > 1 {
		e.Platforms = strings.Join(platforms, ",")
	}
	if !force {
		ok, err := s.images.exists(ctx, s.envsProjectOf(*e), slug, tag)
		if err != nil {
			return err
		}
		if ok {
			e.Status, e.JobName, e.Message = StatusReady, "", ""
			return nil
		}
	}
	builder := s.cfg.BuilderImage
	if builder == "" {
		b, err := s.images.newestBuilder(ctx)
		if err != nil {
			return err
		}
		builder = b
	}
	type build struct{ name, arch, image, cache string }
	builds := []build{{jobName(slug, tag), "amd64", e.Image, slug}}
	if e.Platforms != "" {
		builds = nil
		for _, arch := range platforms {
			cache := slug
			if arch != "amd64" {
				cache = slug + "-" + arch
			}
			builds = append(builds, build{archJobName(slug, tag, arch), arch, repoOf(e.Image), cache})
		}
		if force {
			if err := s.builds.deleteJob(ctx, s.cfg.BuildNamespace, indexJobName(slug, tag)); err != nil {
				return err
			}
		}
	}
	var auth *workspace.Basic
	if e.Private {
		// The clone's access, read now: the token goes into a Secret owned by the build job (gitSecret), never into the job.
		if auth = s.repoAuth(ctx, e.Owner, e.GitURL); auth == nil {
			return msg.Errorf("%w: das Projekt hat keinen Zugang mehr für %s", "%w: the project no longer has an access for %s", ErrInvalidRepo, hostOf(e.GitURL))
		}
	}
	e.JobName = builds[0].name // the amd64 build: its log is the build's log
	for _, b := range builds {
		if force {
			if err := s.builds.deleteJob(ctx, s.cfg.BuildNamespace, b.name); err != nil {
				return err
			}
		}
		job := buildJob(s.cfg, b.name, builder, *e, slug, b.arch, b.image, b.cache, e.Platforms != "")
		withBuildPyPICache(job, s.pypiEnv())
		uid, err := s.builds.createJob(ctx, s.cfg.BuildNamespace, job)
		if errors.Is(err, errAlreadyExists) {
			// Someone else builds the same repository and commit (for a private one: the same project): share the job.
			continue
		}
		if err != nil {
			return err
		}
		// The job's pod waits for its clone's Secret, which the job owns (Kubernetes deletes it with the job).
		if auth != nil {
			if err := s.builds.createSecret(ctx, s.cfg.BuildNamespace, gitSecret(b.name, uid, e.GitURL, *auth)); err != nil {
				_ = s.builds.deleteJob(ctx, s.cfg.BuildNamespace, b.name)
				return fmt.Errorf("clone secret: %w", err)
			}
		}
	}
	e.Status, e.Message = StatusBuilding, ""
	return nil
}

// refresh updates a building environment from its jobs.
func (s *Service) refresh(ctx context.Context, e Environment) Environment {
	if e.Status != StatusBuilding || e.JobName == "" {
		return e
	}
	if e.Platforms != "" {
		return s.refreshPlatforms(ctx, e)
	}
	st, err := s.builds.jobStatus(ctx, s.cfg.BuildNamespace, e.JobName)
	switch {
	case errors.Is(err, ErrNotFound):
		// Job gone (cleaned up after a day): decide by the registry.
		if ok, rerr := s.images.exists(ctx, s.envsProjectOf(e), slugOf(e.Image), tagOf(e.Image)); rerr == nil && ok {
			e.Status = StatusReady
		} else if rerr == nil {
			e.Status, e.Message = StatusFailed, "Build nicht mehr vorhanden, Image fehlt."
		}
	case err != nil:
		s.log.Warnw("build status", "job", e.JobName, "error", err)
		return e
	case st.Succeeded > 0:
		e.Status, e.Message = StatusReady, ""
		if s.ready != nil {
			if err := s.ready(ctx, e); err != nil {
				s.log.Warnw("project image: project not moved to the new build", "image", e.Image, "error", err)
				return e
			}
		}
	case st.Failed > 0:
		e.Status, e.Message = StatusFailed, s.failure(ctx, e.JobName, st)
	default:
		return e
	}
	saved, err := s.store.Save(ctx, e)
	if err != nil {
		s.log.Warnw("save environment", "id", e.ID, "error", err)
		return e
	}
	return saved
}

// failure is why a build job failed, for people: a refusal of the build script itself (lines starting with "dhbw: ", e.g. a repository with a Dockerfile) is the better message, the time limit is named.
func (s *Service) failure(ctx context.Context, job string, st jobStatus) string {
	msg := "Build fehlgeschlagen, Details im Build-Log."
	if log, err := s.builds.jobLog(ctx, s.cfg.BuildNamespace, job, 50); err == nil {
		for _, line := range strings.Split(log, "\n") {
			if m, ok := strings.CutPrefix(strings.TrimSpace(line), "dhbw: "); ok {
				msg = m
				break
			}
		}
	}
	for _, c := range st.Conditions {
		if c.Type == "Failed" && c.Reason == "DeadlineExceeded" {
			msg = "Build hat das Zeitlimit überschritten."
		}
	}
	return msg
}

func slugOf(image string) string {
	repo := image[strings.LastIndex(image, "/")+1:]
	return repo[:strings.Index(repo, ":")]
}

func tagOf(image string) string { return image[strings.LastIndex(image, ":")+1:] }

// Server is a person's JupyterHub server as shown in the UI.
type Server struct {
	Name    string `json:"name"`
	Ready   bool   `json:"ready"`
	Pending string `json:"pending,omitempty"`
	URL     string `json:"url"`
	Profile string `json:"profile,omitempty"`
	Project string `json:"project,omitempty"` // slug of the workspace project it was started in
	Image   string `json:"image,omitempty"`
	// When it started and was last active (JupyterHub's view), for the runtime limits of its profile.
	Started      *time.Time `json:"started,omitempty"`
	LastActivity *time.Time `json:"last_activity,omitempty"`
}

// Servers lists the person's servers.
func (s *Service) Servers(ctx context.Context, user string) ([]Server, error) {
	u, err := s.servers.user(ctx, user)
	if errors.Is(err, ErrNotFound) {
		return []Server{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []Server{}
	for name, sv := range u.Servers {
		srv := Server{Name: name, Ready: sv.Ready, Pending: sv.Pending, URL: strings.TrimRight(s.cfg.JupyterURL, "/") + sv.URL, Started: sv.Started, LastActivity: sv.LastActive}
		if p, ok := sv.UserOptions["profile"].(string); ok {
			srv.Profile = p
		}
		if p, ok := sv.UserOptions["project"].(string); ok {
			srv.Project = p
		}
		if img, ok := sv.UserOptions["image--unlisted-choice"].(string); ok {
			srv.Image = img
		}
		out = append(out, srv)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// StartOptions is what a start chooses: the project, the profile and, for a profile with a GPU, the GPU class. They become the server's user_options, which the hub checks before the start (project, limits, GPU quota) and KubeSpawner applies (the project's environment, the class's queue).
type StartOptions struct {
	Project  string
	Profile  string
	GPUClass string
	// LLMProject is the project whose LLM tokens the server's key draws from (the hub's option llm_project): a slug, NoLLM, or empty = as the project sets it (default_llm_project), else the project itself when it has LLM tokens, else the person's first LLM project.
	LLMProject string
}

// NoLLM is the choice llm_project that starts a server without an LLM key (no OPENAI_API_KEY, no provider "DHBW" in VS Code, none in the agents). Never a project's slug (workspace.validate reserves it); the same value as workspace.NoLLM.
const NoLLM = "none"

// StartServer starts a new named server for the person through the hub API: named <project>-<profile>, with -2, -3 … while that name runs. A stopped server of that name is started again with the new options. The person is created in the hub if they never logged in there.
func (s *Service) StartServer(ctx context.Context, user string, o StartOptions) (Server, error) {
	if err := s.servers.ensureUser(ctx, user); err != nil {
		return Server{}, err
	}
	u, err := s.servers.user(ctx, user)
	if errors.Is(err, ErrNotFound) {
		u, err = &hubUser{}, nil
	}
	if err != nil {
		return Server{}, err
	}
	name := o.Project + "-" + o.Profile
	for i := 2; ; i++ {
		if _, running := u.Servers[name]; !running {
			break
		}
		name = fmt.Sprintf("%s-%s-%d", o.Project, o.Profile, i)
	}
	options := map[string]any{"profile": o.Profile, "project": o.Project}
	if o.LLMProject != "" {
		options["llm_project"] = o.LLMProject
	}
	if o.GPUClass != "" {
		options["gpu_class"] = o.GPUClass
	}
	if err := s.servers.startServer(ctx, user, name, options); err != nil {
		return Server{}, err
	}
	srv := Server{Name: name, Pending: "spawn", Profile: o.Profile, Project: o.Project, URL: strings.TrimRight(s.cfg.JupyterURL, "/") + "/user/" + url.PathEscape(user) + "/" + url.PathEscape(name) + "/"}
	if list, err := s.Servers(ctx, user); err == nil {
		for _, sv := range list {
			if sv.Name == name {
				srv = sv
			}
		}
	}
	return srv, nil
}

// EndServer stops a server but keeps it (named servers stay in the list and can be started again), e.g. when a budget is used up; reason is why, for the research log (research.EndBudget …).
func (s *Service) EndServer(ctx context.Context, user, name, reason string) error {
	s.research.ServerEnding(user, name, reason)
	return s.servers.stopServer(ctx, user, name, false)
}

// StopServer stops (and removes) one of the person's named servers.
func (s *Service) StopServer(ctx context.Context, user, name string) error {
	s.research.ServerEnding(user, name, research.EndStoppedPortal)
	return s.servers.stopServer(ctx, user, name, name != "")
}

// ServerProgress is how far the start of one of the person's servers got (the hub's event log), or why it failed.
func (s *Service) ServerProgress(ctx context.Context, user, name string) (Progress, error) {
	p, err := s.servers.progress(ctx, user, name)
	if err != nil {
		return p, err
	}
	// Steps of the start that are no Kubernetes events: what the server's init containers reported (their termination message), e.g. that the course material could not be fetched.
	if s.pods == nil {
		return p, nil
	}
	pods, err := s.pods.listPods(ctx, s.workspaceNamespace(), "component=singleuser-server,hub.jupyter.org/servername="+name)
	if err != nil {
		return p, nil
	}
	last := 0
	if n := len(p.Events); n > 0 {
		last = p.Events[n-1].Progress
	}
	for _, pod := range pods {
		if pod.Metadata.Annotations["hub.jupyter.org/username"] != user {
			continue
		}
		for _, c := range pod.Status.InitContainerStatuses {
			if t := c.State.Terminated; t != nil && strings.TrimSpace(t.Message) != "" {
				p.Events = append(p.Events, ProgressEvent{Progress: last, Message: strings.TrimSpace(t.Message)})
			}
		}
	}
	return p, nil
}

// NewForTest builds a service without cluster connections (memory store only, a hub without users), for tests of other packages.
func NewForTest(cfg Config) (*Service, error) {
	return newService(cfg, NewMemoryStore(), nil, nil, noHub{}, nil, nil), nil
}

type noHub struct{}

func (noHub) user(context.Context, string) (*hubUser, error)                    { return nil, ErrNotFound }
func (noHub) ensureUser(context.Context, string) error                          { return nil }
func (noHub) startServer(context.Context, string, string, map[string]any) error { return nil }
func (noHub) stopServer(context.Context, string, string, bool) error            { return nil }
func (noHub) progress(context.Context, string, string) (Progress, error) {
	return Progress{Events: []ProgressEvent{}}, nil
}

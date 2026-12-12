package workspace

import (
	"context"
	"crypto/cipher"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pfisterer/cloud-self-service-golib/calendar"
	"github.com/pfisterer/cloud-self-service-golib/msg"
	"github.com/pfisterer/cloud-self-service-golib/promtext"
)

// Profile is one entry of JupyterHub's profile list, as far as projects need it. GPU: its servers or kernels use a GPU, of the class chosen at the start.
type Profile struct {
	Slug string `json:"slug" example:"gpu"`
	Name string `json:"name" example:"GPU"`
	GPU  bool   `json:"gpu,omitempty"`
	// Runtime limits JupyterHub enforces (same inventory values): the server ends after IdleMinutes without activity, after MaxHours at the latest; 0 when not configured. Since the release times (release.go) they are the defaults where neither budget nor project sets one.
	IdleMinutes int `json:"idle_minutes,omitempty" example:"30"`
	MaxHours    int `json:"max_hours,omitempty" example:"4"`
}

// Config is the catalogue (from the inventory, next to the JupyterHub profiles; the GPU classes from the GPU administration). Projects come only from the budget tree (/v1/tree).
type Config struct {
	Profiles   []Profile  `json:"profiles"`
	GPUClasses []GPUClass `json:"gpuClasses"`
	Bases      []Base     `json:"bases"`
	// ScratchDefaultGB is the local storage (GB, ephemeral storage outside the home) of a workspace or GPU kernel whose budget sets none; ScratchMaxGB the most any project gets (scratch.go). 0 = 1 and 200.
	ScratchDefaultGB int `json:"scratchDefaultGB"`
	ScratchMaxGB     int `json:"scratchMaxGB"`
	// ReleaseDefaults are the release times per kind where no budget (and no project) sets any (kindDefaults in release.go): what an empty field in the budget's maximums or the project's times stands for. Every time set.
	ReleaseDefaults Release `json:"releaseDefaults"`
	// StorageBackendDefault is the storage of new projects (Project.StorageBackend): empty or BackendJuiceFS, or BackendSMB.
	StorageBackendDefault string `json:"storageBackendDefault"`
}

// GPUClass is a combination of pool and tier of the GPU administration (docs/bauplan.md 10.13): what the tree grants (ws-gpus-<id>, ws-gpu-hours-<id>) and what a start chooses.
type GPUClass struct {
	ID       string   `json:"id" example:"general-medium"`
	Name     string   `json:"name" example:"General · medium"`
	Pool     string   `json:"pool" example:"general"`
	PoolName string   `json:"pool_name" example:"General"`
	Tier     string   `json:"tier" example:"medium"`
	TierName string   `json:"tier_name" example:"medium"`
	Nodes    int      `json:"nodes"`
	GPUs     float64  `json:"gpus"`               // GPUs of its ready nodes right now
	Archs    []string `json:"archs,omitempty"`    // architectures of its nodes (amd64, arm64)
	Hardware string   `json:"hardware,omitempty"` // what a GPU of the class is, e.g. "L4-3Q · 3 GB"
	Products string   `json:"products,omitempty"`
	// Replaces is the id from before pools this class took over; the tree renames its resources once.
	Replaces string `json:"replaces,omitempty"`
	// Lends: its pool lends idle GPUs to the other pools of the tier.
	Lends bool `json:"lends"`
}

// RenameGPUClass moves every project from an old class id to a new one: its classes, GPUs per class and budgets. For a renamed pool or tier; idempotent.
func (s *Service) RenameGPUClass(ctx context.Context, old, new string) (int, error) {
	list, err := s.store.List(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range list {
		changed := false
		for i, c := range p.GPUClasses {
			if c == old {
				p.GPUClasses[i], changed = new, true
			}
		}
		p.GPUClasses = slices.Compact(slices.Sorted(slices.Values(p.GPUClasses)))
		if v, ok := p.GPUsByClass[old]; ok {
			delete(p.GPUsByClass, old)
			p.GPUsByClass[new] = max(p.GPUsByClass[new], v)
			changed = true
		}
		for i := range p.Budgets {
			if p.Budgets[i].GPUClass == old {
				p.Budgets[i].GPUClass, changed = new, true
			}
		}
		if changed {
			if err := s.store.Update(ctx, &p); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

// Base is one version of a base of the projects' environments (dhbw-workspace-images at its release): a project runs it, or an image built on it from Git. A project keeps its version (ImageBase is the version's id) until somebody changes it; a new version is a new entry, not a replacement (base_versions.go).
type Base struct {
	ID      string `json:"id" example:"pytorch-2.11-cu13"`
	Name    string `json:"name" example:"PyTorch 2.11 · CUDA 13"`
	Image   string `json:"image" example:"registry.gpu.services.dhbw.cloud/platform/base-pytorch:v2.0.0"`
	Default bool   `json:"default,omitempty"` // the version new projects get
	// Archs are the architectures the base is built for (images.yaml platforms); empty = amd64.
	Archs []string `json:"archs,omitempty" example:"amd64,arm64"`
	// Family groups the versions of one base (python, pytorch, tensorflow); also the id projects had before versions.
	Family  string `json:"family,omitempty" example:"pytorch"`
	Version string `json:"version,omitempty" example:"2.11-cu13"`
	// Status "deprecated": the version runs out: no new project can choose it, the projects on it keep it until ReplacedBy takes its place at EndOfLife (YYYY-MM-DD; empty = when the last project on it has ended). Empty = current.
	Status     string `json:"status,omitempty" enums:"deprecated"`
	ReplacedBy string `json:"replaced_by,omitempty" example:"pytorch-2.12-cu13"`
	EndOfLife  string `json:"end_of_life,omitempty" example:"2027-03-31"`
	// Projects and LastEnd: in the catalogue, how many active projects run the version and the latest day one of them ends (nil when one has no end).
	Projects int        `json:"projects"`
	LastEnd  *time.Time `json:"last_end,omitempty"`
}

// Deprecated tells whether the version runs out.
func (b Base) Deprecated() bool { return b.Status == "deprecated" }

// Running is a running (or waiting) workspace pod, for the limits on concurrent use.
type Running struct {
	Server   string // pod name; a restart of the same server does not count twice
	Person   string
	Project  string
	Profile  string
	GPUClass string
	CPU      float64
	RAMGB    float64
	GPUs     float64
}

// Refusal is a start that the project does not allow, with a reason for the person in German and English. Kind is what refused it, for the metrics (StartResults); empty for refusals outside a start.
type Refusal struct {
	Reason msg.Text
	Kind   string
}

// Error is the reason in German, for the log and for JupyterHub, which shows it at a refused start.
func (r *Refusal) Error() string { return r.Reason.String() }

// Text is the reason in both languages (msg.Localized), for the answers of the API.
func (r *Refusal) Text() msg.Text { return r.Reason }

// refuse is a Refusal whose reason is msg.F(de, en, args...).
func refuse(de, en string, args ...any) error { return &Refusal{Reason: msg.F(de, en, args...)} }

// Invalid is an input that is wrong in itself (a name, a range, an unknown id), as opposed to a Refusal by the project's rules or state: 400 here, a Refusal 409 (decided 10.11.2026).
type Invalid struct{ Reason msg.Text }

func (e *Invalid) Error() string { return e.Reason.String() }

// Text is the reason in both languages (msg.Localized).
func (e *Invalid) Text() msg.Text { return e.Reason }

// invalid is an Invalid whose reason is msg.F(de, en, args...).
func invalid(de, en string, args ...any) error { return &Invalid{Reason: msg.F(de, en, args...)} }

// refuseStart is a refusal of a start, of a kind of StartResults.
func refuseStart(kind, de, en string, args ...any) error {
	return &Refusal{Reason: msg.F(de, en, args...), Kind: kind}
}

// dateOf is a day for people: 31.12.2026 in German, 2026-12-31 in English.
func dateOf(t time.Time) msg.Text { return msg.T(t.Format("02.01.2006"), t.Format("2006-01-02")) }

// Service is the projects' logic.
type Service struct {
	store   Store
	cfg     Config
	running func(ctx context.Context) ([]Running, error)
	budget  BudgetCheck
	usage   UsageReader
	// reservations are what running and waiting batch jobs still hold of the GPU-hours budgets (SetJobReservations); nil = no jobs.
	reservations Reservations
	llm          LLMUsed
	now          func() time.Time
	storage      storageState
	inspect      ImageInspector
	// imageMax and imageHint are the size limit and hint of project images (SetImageLimits); 0 = the defaults.
	imageMax, imageHint int64
	// scans reads Harbor's vulnerability scans (SetImageScans); scanRead is when the scan of a project's image was last read (key: slug and image).
	scans    ImageScanReader
	scanHost string
	scanRead sync.Map
	// unpullable are finished project images whose registry did not answer at the last check; the prepull leaves them out, so one broken image does not hold up the others.
	unpullable sync.Map
	// materialOK is when the material of a repository and branch was last fetchable (checkMaterial).
	materialOK sync.Map
	builds     ImageBuilder
	classes    func(ctx context.Context) ([]GPUClass, error)
	// Credentials (credentials.go): their store, the cipher of the tokens and where the projects' secrets go; nil = none.
	creds       CredentialStore
	aead        cipher.AEAD
	credSecrets CredentialSecrets
	// credGone are the projects deleted since this process started, whose secrets every sync removes (cheap: the GPU part remembers what is gone).
	credGone map[string]bool
	credMu   sync.Mutex
	// privateImages is the prefix (<registry>/<private project>/) of images built from private repositories and privatePull the robot that pulls them (SetPrivateImages); empty = none.
	privateImages string
	privatePull   Basic
	// starts counts the start decisions (metrics.go); in memory, back to zero on a restart.
	starts *promtext.CounterVec
	// maintenance is the reason while the global maintenance holds, zero otherwise (SetMaintenance); nil = never.
	maintenance func(ctx context.Context) msg.Text
}

// BudgetCheck refuses a start whose budget is used up (W4); nil = no budgets.
type BudgetCheck func(ctx context.Context, p Project, person string, gpuClass string) error

func NewService(store Store, cfg Config, running func(ctx context.Context) ([]Running, error)) *Service {
	return &Service{store: store, cfg: cfg, running: running, now: time.Now, starts: newStartCounter(cfg)}
}

// SetMaintenance sets where a start learns of a maintenance (the GPU part's switch): while it holds, every start and GPU kernel is refused with its reason.
func (s *Service) SetMaintenance(f func(ctx context.Context) msg.Text) { s.maintenance = f }

// SetGPUClasses sets where the GPU classes come from (the GPU administration); without it any class is accepted (no GPU cluster).
func (s *Service) SetGPUClasses(f func(ctx context.Context) ([]GPUClass, error)) { s.classes = f }

// GPUClasses are the classes of the GPU administration; nil without it or when it cannot be read.
func (s *Service) GPUClasses(ctx context.Context) []GPUClass {
	if s.classes == nil {
		return nil
	}
	out, err := s.classes(ctx)
	if err != nil {
		return nil
	}
	return out
}

// knownClass tells whether a class exists; without a GPU administration every class does.
func (s *Service) knownClass(id string) bool {
	if s.classes == nil {
		return true
	}
	return slices.ContainsFunc(s.GPUClasses(context.Background()), func(c GPUClass) bool { return c.ID == id })
}

// ClassName names a class for people ("General · medium"); the id when unknown.
func (s *Service) ClassName(ctx context.Context, id string) string {
	for _, c := range s.GPUClasses(ctx) {
		if c.ID == id {
			return c.Name
		}
	}
	return id
}

func (s *Service) Catalog(ctx context.Context) Config {
	classes := s.GPUClasses(ctx)
	if classes == nil {
		classes = []GPUClass{}
	}
	return Config{Profiles: s.cfg.Profiles, GPUClasses: classes, Bases: s.basesInUse(ctx), ReleaseDefaults: s.ReleaseDefaults()}
}

// Public is the catalogue without what it says about projects: how many run a base and when the last of them ends. For people without access to workspaces.
func (c Config) Public() Config {
	bases := make([]Base, len(c.Bases))
	for i, b := range c.Bases {
		b.Projects, b.LastEnd = 0, nil
		bases[i] = b
	}
	c.Bases = bases
	return c
}

func (s *Service) profile(slug string) (Profile, bool) {
	for _, p := range s.cfg.Profiles {
		if p.Slug == slug {
			return p, true
		}
	}
	return Profile{}, false
}

// Mine is a project with the person's role in it and its budgets as far as used (by the person for budgets per person).
// withLists is the project with empty lists and maps instead of nil, so the API answers [] and {} as its description says (generated clients reject null there).
func (p Project) withLists() Project {
	if p.Members == nil {
		p.Members = []Member{}
	}
	if p.Profiles == nil {
		p.Profiles = []string{}
	}
	if p.GPUClasses == nil {
		p.GPUClasses = []string{}
	}
	if p.Budgets == nil {
		p.Budgets = []Budget{}
	}
	if p.LLMModels == nil {
		p.LLMModels = []string{}
	}
	if p.GPUsByClass == nil {
		p.GPUsByClass = map[string]int{}
	}
	if p.Groups == nil {
		p.Groups = []Group{}
	}
	return p
}

type Mine struct {
	Project
	Role         string         `json:"role" enums:"reader,member,manager,admin"`
	BudgetStatus []BudgetStatus `json:"budget_status"`
	// ImageBuild is the state of the project image's build from Git (ImageGitURL); nil = none.
	ImageBuild *ImageBuild `json:"image_build,omitempty"`
	// ReleaseCeiling is the most the project may choose as release times, per kind (every time set; max_hours 0 = no upper bound allowed); ReleaseEffective what its servers and GPU kernels enforce now (seconds).
	ReleaseCeiling   Release          `json:"release_ceiling"`
	ReleaseEffective EffectiveRelease `json:"release_effective"`
	// ScratchEffectiveGB is the local storage in GB its servers and GPU kernels get (the budget's or the default; scratch.go).
	ScratchEffectiveGB int `json:"scratch_effective_gb" example:"1"`
	// Areas are the folders below ~/dhbw the person's servers, GPU kernels, jobs and file transfers mount in the project (AreasFor); empty without storage.
	Areas []Area `json:"areas"`
	// GroupSeats are the project's groups for joining one (GroupSeat: how full, whether one's own, members only of one's own) while joining is open; missing when it is closed.
	GroupSeats []GroupSeat `json:"group_seats,omitempty"`
}

// ForPerson lists the active projects the person belongs to; admins (all=true) get every project, with role "admin" where they are no member.
func (s *Service) ForPerson(ctx context.Context, tokens []string, person string, all bool) ([]Mine, error) {
	list, err := s.store.List(ctx)
	if err != nil {
		return nil, err
	}
	out := []Mine{}
	for _, p := range list {
		role := p.RoleOf(tokens)
		if role == "" && all {
			role = "admin"
		}
		if role == "" || (!all && !p.Active(s.now())) || p.NoWorkspaces {
			continue
		}
		m := Mine{Project: p.withLists(), Role: role, BudgetStatus: []BudgetStatus{}, ReleaseCeiling: s.ReleaseCeiling(p), ReleaseEffective: s.EffectiveRelease(p), ScratchEffectiveGB: s.ScratchGB(p), Areas: p.AreasFor(tokens, role)}
		if m.Areas == nil {
			m.Areas = []Area{}
		}
		// Who is in which group is the managers' business: everybody else sees only the groups they belong to, and not who changed the project last (during the group choice, who chose last). Nor who else is in the project: of the members only their own entries (the person, or a group they are in), as the budget tree shows a project to its members.
		if role != RoleManager && role != "admin" {
			m.Groups = slices.DeleteFunc(slices.Clone(m.Groups), func(g Group) bool { return g.Archived || !g.inGroup(tokens) })
			m.Members = slices.DeleteFunc(slices.Clone(m.Members), func(x Member) bool { return !slices.Contains(tokens, x.Token) })
			m.UpdatedBy = ""
		} else {
			// What each group's folder holds, so removing one (which deletes its folder) is not a surprise.
			m.Groups = slices.Clone(m.Groups)
			for i, g := range m.Groups {
				if gib, ok := s.groupUsedGiB(p.Slug, g.ID); ok {
					m.Groups[i].UsedGiB = &gib
				}
			}
		}
		m.GroupSeats = p.GroupSeats(tokens)
		if p.ImageGitURL != "" && s.builds != nil {
			if b, err := s.builds.ProjectImageBuild(ctx, p.Slug); err == nil {
				m.ImageBuild = b
			}
		}
		if person != "" {
			if st, err := s.BudgetStatus(ctx, p, person); err == nil {
				m.BudgetStatus = st
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// NoLLM is the value of DefaultLLMProject (and of a start's llm_project, gpu.NoLLM) for workspaces without LLM key.
const NoLLM = "none"

var slugRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

func (s *Service) validate(p *Project) error {
	p.Slug = strings.ToLower(strings.TrimSpace(p.Slug))
	p.Name = strings.TrimSpace(p.Name)
	if !slugRE.MatchString(p.Slug) {
		return invalid("Kurzname ungültig: Kleinbuchstaben, Ziffern und Bindestriche, höchstens 40 Zeichen.", "Invalid short name: lowercase letters, digits and hyphens, at most 40 characters.")
	}
	// "none" is the start without LLM (llm_project, gpu.NoLLM; DefaultLLMProject), never a project.
	if p.Slug == NoLLM {
		return invalid("Kurzname „none“ ist reserviert.", "The short name “none” is reserved.")
	}
	if p.Name == "" {
		p.Name = p.Slug
	}
	for i, m := range p.Members {
		m.Token = strings.TrimSpace(m.Token)
		if !strings.HasPrefix(m.Token, "user:") && !strings.HasPrefix(m.Token, "group:") {
			return invalid("Mitglied %q: user:<E-Mail> oder group:<Gruppe>.", "Member %q: user:<e-mail> or group:<group>.", m.Token)
		}
		if m.Role == "" {
			m.Role = RoleMember
		}
		if roleRank[m.Role] == 0 {
			return invalid("Rolle %q unbekannt (reader, member, manager).", "Unknown role %q (reader, member, manager).", m.Role)
		}
		p.Members[i] = m
	}
	if err := validateGroups(p); err != nil {
		return err
	}
	switch p.SharedWrite {
	case "":
		p.SharedWrite = SharedWriteAll
	case SharedWriteAll, SharedWriteManagers:
	default:
		return invalid("Schreibrecht im gemeinsamen Ordner: %q oder %q.", "Write access to the shared folder: %q or %q.", SharedWriteAll, SharedWriteManagers)
	}
	for _, gb := range []int{p.StorageHomeGB, p.StorageProjectGB} {
		if gb < 0 || (p.StorageGB > 0 && gb > p.StorageGB) {
			return invalid("Speichergrenzen zwischen 0 und %d GB (der Speicher des Projekts).", "Storage limits between 0 and %d GB (the project's storage).", p.StorageGB)
		}
	}
	p.Profiles = s.knownProfiles(p.Profiles)
	// The version is stored as chosen: an empty base or the id of a family from before versions becomes the version it stands for, so a new default version changes nothing for the project.
	if len(s.cfg.Bases) > 0 {
		b, ok := s.base(p.ImageBase)
		if !ok {
			return invalid("Basis %q gibt es nicht.", "There is no base %q.", p.ImageBase)
		}
		p.ImageBase = b.ID
	}
	for _, c := range p.GPUClasses {
		if !s.knownClass(c) {
			return invalid("GPU-Klasse %q gibt es nicht.", "There is no GPU class %q.", c)
		}
	}
	l := p.Limits
	if l.ServersPerPerson < 0 || l.CPUPerPerson < 0 || l.RAMGBPerPerson < 0 || l.GPUsPerPerson < 0 || p.LLMMTokens < 0 || p.LLMRPM < 0 || p.LLMTPM < 0 {
		return invalid("Grenzen dürfen nicht negativ sein.", "Limits must not be negative.")
	}
	if err := checkJobLimits(l); err != nil {
		return err
	}
	if p.BatchPriority != "" && p.BatchPriority != BatchGuaranteed {
		return invalid("Priorität der Batch-Jobs: leer (verdrängbar) oder %q.", "Priority of the batch jobs: empty (preemptible) or %q.", BatchGuaranteed)
	}
	for c, n := range p.GPUsByClass {
		if n < 0 || !s.knownClass(c) {
			return invalid("GPUs der Klasse %q: Klasse unbekannt oder Zahl negativ.", "GPUs of class %q: unknown class or negative number.", c)
		}
	}
	// A person cannot hold more GPUs than the project has: without a GPU class that is none, so a limit set before the classes went (or by hand) would only mislead.
	if c := ProjectGPUCap(*p); c >= 0 && p.Limits.GPUsPerPerson > c {
		p.Limits.GPUsPerPerson = c
	}
	for _, b := range p.Budgets {
		_, unit := units[b.Unit]
		_, window := windows[b.Window]
		if !unit || !window || b.Amount < 0 {
			return invalid("Budget ungültig: Einheit server_hours, vcpu_hours, ram_gb_hours oder gpu_hours; Fenster %s; Menge nicht negativ.", "Invalid budget: unit server_hours, vcpu_hours, ram_gb_hours or gpu_hours; window %s; amount not negative.", strings.Join(calendar.Names(), ", "))
		}
	}
	return nil
}

// ProjectGPUCap is how many GPUs the project can have at the same time: the sum over its GPU classes, 0 without a class, -1 when a class has no cap of its own (gpus_by_class without an entry).
func ProjectGPUCap(p Project) int {
	total := 0
	for _, c := range p.GPUClasses {
		n, ok := p.GPUsByClass[c]
		if !ok || n == 0 {
			return -1
		}
		total += n
	}
	return total
}

func (s *Service) Get(ctx context.Context, slug string) (Project, error) {
	return s.store.Get(ctx, slug)
}

// MayManage is the one rule for "admins and the project's managers": an admin manages every project; anyone else manages project slug when it holds them as a manager. A project that is unknown or not theirs (no role in it) is ErrNotFound, so its existence is not told; a member without the manager role gets false.
func (s *Service) MayManage(ctx context.Context, tokens []string, admin bool, slug string) (bool, error) {
	if admin {
		return true, nil
	}
	p, err := s.store.Get(ctx, slug)
	if err != nil {
		return false, err
	}
	switch p.RoleOf(tokens) {
	case "":
		return false, ErrNotFound
	case RoleManager:
		return true, nil
	}
	return false, nil
}

// Update replaces a project. A manager (asAdmin=false) may change only the description, the members, the groups and their group choice, who writes the shared folder, the storage limits inside the volume, the environment (base, project image, its automatic updates), the material, the project's release times (within the budget's) and the LLM project of its workspaces, in every project; everything else is kept. In a tree-managed project the tree's fields (keepTreeFields) stay the tree's whoever writes, so there the members do too; admins set the rest (limits, profiles, own budgets).
//
// p.UpdatedAt is the version the client loaded (decided 17.11.2026): when set and the stored project's differs, the project changed meanwhile (another manager, somebody joining a group, the tree, a finished build) and Update refuses with ErrConflict instead of overwriting it; checked once at the start and again under the lock of the write (Store.Modify), so a change during the slower checks in between is not lost either. Without a version (older clients, admin tools) nothing is checked and the last write wins, as before.
func (s *Service) Update(ctx context.Context, p Project, by string, asAdmin bool) (Project, error) {
	version := p.UpdatedAt
	cur, err := s.store.Get(ctx, p.Slug)
	if err != nil {
		return Project{}, err
	}
	if !version.IsZero() && !sameVersion(version, cur.UpdatedAt) {
		return Project{}, ErrConflict
	}
	if !asAdmin {
		desc, members, base, image, gitURL, gitRef, auto, material, materialRef, release, llm, groups := p.Description, p.Members, p.ImageBase, p.ProjectImage, p.ImageGitURL, p.ImageGitRef, p.ImageAutoUpdate, p.MaterialGitURL, p.MaterialGitRef, p.Release, p.DefaultLLMProject, p.Groups
		sharedWrite, homeGB, projectGB, choice, places := p.SharedWrite, p.StorageHomeGB, p.StorageProjectGB, p.GroupChoice, p.GroupMaxMembers
		p = cur
		p.Description, p.Members, p.ImageBase, p.ProjectImage, p.ImageGitURL, p.ImageGitRef, p.ImageAutoUpdate, p.MaterialGitURL, p.MaterialGitRef, p.Release, p.DefaultLLMProject, p.Groups = desc, members, base, image, gitURL, gitRef, auto, material, materialRef, release, llm, groups
		p.SharedWrite, p.StorageHomeGB, p.StorageProjectGB, p.GroupChoice, p.GroupMaxMembers = sharedWrite, homeGB, projectGB, choice, places
	}
	if cur.Managed() {
		keepTreeFields(&p, cur)
	}
	p.StorageBackend = cur.StorageBackend
	if err := s.validate(&p); err != nil {
		return Project{}, err
	}
	if err := newGroupTokens(p, cur); err != nil {
		return Project{}, err
	}
	if b, _ := s.base(p.ImageBase); b.Deprecated() && b.ID != cur.ImageBase {
		return Project{}, refuse("%s läuft aus und ist für Projekte nicht mehr wählbar; stattdessen %s.", "%s is being phased out and can no longer be chosen for projects; use %s instead.", b.Name, s.baseName(b.ReplacedBy))
	}
	if err := s.applyProjectImage(ctx, &p, cur, asAdmin); err != nil {
		return Project{}, err
	}
	if err := s.applyMaterial(ctx, &p, cur); err != nil {
		return Project{}, err
	}
	if err := withinTree(p); err != nil {
		return Project{}, err
	}
	if err := s.applyRelease(&p, cur); err != nil {
		return Project{}, err
	}
	// Only a changed value is checked: a project whose LLM project lost its tokens stays editable (the start then gives no key).
	p.DefaultLLMProject = strings.TrimSpace(p.DefaultLLMProject)
	if p.DefaultLLMProject != cur.DefaultLLMProject {
		if err := s.checkDefaultLLM(ctx, p); err != nil {
			return Project{}, err
		}
	}
	// Like the release times, only a changed value is checked: a project above a lowered upper bound stays editable (ScratchGB caps it where it is used).
	if p.ScratchGB != cur.ScratchGB {
		if err := s.checkScratch(p); err != nil {
			return Project{}, err
		}
	}
	p.UpdatedBy = by
	return s.store.Modify(ctx, p.Slug, func(stored *Project) error {
		if !version.IsZero() && !sameVersion(version, stored.UpdatedAt) {
			return ErrConflict
		}
		*stored = p
		return nil
	})
}

// checkDefaultLLM: the LLM project of the workspaces is empty, NoLLM or a project with LLM tokens. Whether each member may draw from it is decided at every start.
func (s *Service) checkDefaultLLM(ctx context.Context, p Project) error {
	if p.DefaultLLMProject == "" || p.DefaultLLMProject == NoLLM {
		return nil
	}
	llm, err := s.store.Get(ctx, p.DefaultLLMProject)
	if errors.Is(err, ErrNotFound) || (err == nil && llm.LLMMTokens <= 0) {
		return refuse("„%s“ ist kein Projekt mit LLM-Tokens.", "“%s” is no project with LLM tokens.", p.DefaultLLMProject)
	}
	return err
}

func (s *Service) Delete(ctx context.Context, slug string) error {
	if err := s.store.Delete(ctx, slug); err != nil {
		return err
	}
	s.forgetBuilds(ctx, slug)
	if s.creds != nil {
		list, _ := s.creds.List(ctx, slug)
		for _, c := range list {
			_ = s.creds.Delete(ctx, slug, c.Host)
		}
		// Its secrets go now and, should that fail, at the next pass of the sync.
		s.credMu.Lock()
		if s.credGone == nil {
			s.credGone = map[string]bool{}
		}
		s.credGone[slug] = true
		s.credMu.Unlock()
		_ = s.SyncCredentialSecrets(ctx)
	}
	return nil
}

// StartRequest is what the hub asks before it starts a server.
type StartRequest struct {
	Person  string  `json:"user"`
	Project string  `json:"project"`
	Profile string  `json:"profile"`
	Server  string  `json:"server,omitempty"` // pod name of the server to start, so its own old pod does not count
	CPU     float64 `json:"cpu"`
	RAMGB   float64 `json:"ram_gb"`
	GPUs    float64 `json:"gpus"`
	// GPUClass is the class chosen at the start; empty = the project's only one.
	GPUClass string `json:"gpu_class,omitempty"`
	// Kernel: a GPU kernel of a running "CPU + GPU-Kernel" server (no new server, so the limit on servers does not apply).
	Kernel bool `json:"-"`
}

// noProjectAccess refuses a project that does not exist and one the person is no member of alike: a refusal must not tell which slugs exist, nor name a foreign project.
var noProjectAccess = msg.T("Projekt nicht gefunden oder kein Zugang.", "Project not found or no access.")

// CheckStart decides whether a person may start a profile in a project now. The reason of a refusal is shown in JupyterHub. Every decision is counted (aiaas_workspace_starts_total, metrics.go).
func (s *Service) CheckStart(ctx context.Context, tokens []string, r StartRequest) error {
	err := s.checkStart(ctx, tokens, r)
	s.countStart(r, err)
	return err
}

func (s *Service) checkStart(ctx context.Context, tokens []string, r StartRequest) error {
	if s.maintenance != nil {
		if reason := s.maintenance(ctx); !reason.IsZero() {
			return &Refusal{Reason: reason, Kind: "maintenance"}
		}
	}
	if r.Project == "" {
		return refuseStart("project", "Kein Projekt gewählt.", "No project chosen.")
	}
	p, err := s.store.Get(ctx, r.Project)
	if errors.Is(err, ErrNotFound) {
		return refuseStart("project", "%s", "%s", noProjectAccess)
	}
	if err != nil {
		return err
	}
	if p.RoleOf(tokens) == "" {
		return refuseStart("project", "%s", "%s", noProjectAccess)
	}
	if !p.Active(s.now()) {
		return refuseStart("project", "Projekt „%s“ ist am %s abgelaufen.", "Project “%s” ended on %s.", p.Name, dateOf(*p.EndsAt))
	}
	if p.NoWorkspaces {
		return refuseStart("project", "Projekt „%s“ hat keine Workspaces, nur LLM-Tokens.", "Project “%s” has no workspaces, only LLM tokens.", p.Name)
	}
	if p.ImagePending() {
		return refuseStart("image_error", "Die Umgebung von Projekt „%s“ ist noch nicht gebaut. Der Bau und sein Protokoll stehen in den Projekteinstellungen (Workspaces); gestartet werden kann, sobald er fertig ist.", "The environment of project “%s” is not built yet. The build and its log are in the project settings (Workspaces); it can be started once the build is done.", p.Name)
	}
	if !p.Allows(r.Profile) {
		return refuseStart("no_profile", "Workspace-Art %q ist im Projekt „%s“ nicht freigegeben.", "Workspace kind %q is not enabled in project “%s”.", r.Profile, p.Name)
	}
	if r.Profile == SplitProfile && !p.Derived() {
		return refuseStart("no_profile", "„CPU + GPU-Kernel“ braucht eine Umgebung auf einer unserer Basen; das Image des Projekts „%s“ ist keine. Stattdessen „CPU“ oder „GPU“ wählen.", "“CPU + GPU kernel” needs an environment on one of our bases; the image of project “%s” is none. Choose “CPU” or “GPU” instead.", p.Name)
	}
	class := ""
	if r.GPUs > 0 {
		if p.Limits.GPUsPerPerson == 0 || len(p.GPUClasses) == 0 {
			return refuseStart("gpu_class", "Im Projekt „%s“ sind keine GPUs freigegeben.", "No GPUs are enabled in project “%s”.", p.Name)
		}
		class = r.GPUClass
		if class == "" && len(p.GPUClasses) == 1 {
			class = p.GPUClasses[0]
		}
		if class == "" {
			return refuseStart("gpu_class", "Bitte eine GPU-Klasse wählen.", "Please choose a GPU class.")
		}
		if !p.AllowsGPUClass(class) {
			return refuseStart("gpu_class", "GPU-Klasse %s ist im Projekt „%s“ nicht freigegeben.", "GPU class %s is not enabled in project “%s”.", s.ClassName(ctx, class), p.Name)
		}
	}
	running, err := s.running(ctx)
	if err != nil {
		return err
	}
	var servers int
	var cpu, ram, gpus, classGPUs float64
	for _, x := range running {
		// Batch jobs have their own limits (CheckJob); Kueue decides between them and the workspaces.
		if (!r.Kernel && x.Server == r.Server) || x.Project != p.Slug || x.Profile == JobProfile {
			continue
		}
		if class != "" && x.GPUClass == class {
			classGPUs += x.GPUs
		}
		if !strings.EqualFold(x.Person, r.Person) {
			continue
		}
		if x.Profile != KernelProfile {
			servers++
		}
		cpu += x.CPU
		ram += x.RAMGB
		gpus += x.GPUs
	}
	l := p.Limits
	switch {
	case !r.Kernel && l.ServersPerPerson > 0 && servers >= l.ServersPerPerson:
		return refuseStart("limit", "Im Projekt „%s“ %s gleichzeitig möglich; schon %d laufen. Einen anderen Workspace zuerst beenden.", "In project “%s” %s possible at the same time; %d are already running. Stop another workspace first.", p.Name, plural(l.ServersPerPerson, msg.T("ist 1 Workspace", "1 workspace is"), msg.T("sind %d Workspaces", "%d workspaces are")), servers)
	case l.CPUPerPerson > 0 && cpu+r.CPU > l.CPUPerPerson+1e-9:
		return refuseStart("limit", "Im Projekt „%s“ sind %g Kerne gleichzeitig möglich; belegt sind %g, dieser Workspace bräuchte %g.", "In project “%s” %g cores are possible at the same time; %g are in use, this workspace would need %g.", p.Name, l.CPUPerPerson, cpu, r.CPU)
	case l.RAMGBPerPerson > 0 && ram+r.RAMGB > l.RAMGBPerPerson+1e-9:
		return refuseStart("limit", "Im Projekt „%s“ sind %g GB Speicher gleichzeitig möglich; belegt sind %.1f, dieser Workspace bräuchte %.1f.", "In project “%s” %g GB of memory are possible at the same time; %.1f are in use, this workspace would need %.1f.", p.Name, l.RAMGBPerPerson, ram, r.RAMGB)
	case r.GPUs > 0 && gpus+r.GPUs > float64(l.GPUsPerPerson):
		return refuseStart("limit", "Im Projekt „%s“ %s gleichzeitig möglich, und %g ist schon in Benutzung. Das andere zuerst beenden.", "In project “%s” %s possible at the same time, and %g is already in use. Stop the other one first.", p.Name, plural(l.GPUsPerPerson, msg.T("ist 1 GPU", "1 GPU is"), msg.T("sind %d GPUs", "%d GPUs are")), gpus)
	case r.GPUs > 0 && p.GPUsByClass[class] > 0 && classGPUs+r.GPUs > float64(p.GPUsByClass[class]):
		return refuseStart("gpu_busy", "Alle %d GPUs der Klasse %s im Projekt „%s“ sind gerade belegt.", "All %d GPUs of class %s in project “%s” are in use right now.", p.GPUsByClass[class], s.ClassName(ctx, class), p.Name)
	}
	if !r.Kernel {
		if err := s.checkMaterial(ctx, p); err != nil {
			return err
		}
	}
	if s.budget != nil {
		err := s.budget(ctx, p, r.Person, class)
		if rf := (*Refusal)(nil); errors.As(err, &rf) && rf.Kind == "" {
			rf.Kind = "budget"
		}
		return err
	}
	return nil
}

// materialFresh is how long a successful check of a project's material counts, so not every start asks the Git server.
const materialFresh = 10 * time.Minute

// checkMaterial refuses a start whose course material cannot be fetched (repository gone, private, branch deleted, server unreachable): the server would start without it, which nobody notices until the folder is empty. A success is remembered for materialFresh.
func (s *Service) checkMaterial(ctx context.Context, p Project) error {
	if p.MaterialGitURL == "" || s.builds == nil {
		return nil
	}
	key := p.MaterialGitURL + "#" + p.MaterialGitRef
	if at, ok := s.materialOK.Load(key); ok && s.now().Sub(at.(time.Time)) < materialFresh {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	if _, err := s.builds.CheckGitBranch(ctx, p.MaterialGitURL, p.MaterialGitRef, s.credentialFor(ctx, p.Slug, hostOfGit(p.MaterialGitURL))); err != nil {
		return refuseStart("material_error", "Das Material des Projekts „%s“ (%s) ist nicht abrufbar: %v. Ohne Material startet der Workspace nicht; das Repository steht in den Workspace-Einstellungen des Projekts.", "The material of project “%s” (%s) cannot be fetched: %v. Without its material the workspace does not start; the repository is set in the project's workspace settings.", p.Name, p.MaterialGitURL, err)
	}
	s.materialOK.Store(key, s.now())
	return nil
}

// plural is one for n == 1, else many with n filled in, in both languages.
func plural(n int, one, many msg.Text) msg.Text {
	if n == 1 {
		return one
	}
	return msg.F(many.In(msg.DE), many.In(msg.EN), n)
}

package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pfisterer/llm-management-api/internal/cluster/usage"
)

// TreeBudget is a project's share of a budget in the budget tree: an amount per window for the whole project; 0 = no cap.
type TreeBudget struct {
	Unit     string `json:"unit" example:"gpu_hours" enums:"server_hours,vcpu_hours,ram_gb_hours,gpu_hours,llm_mtokens,storage_gb"`
	GPUClass string `json:"gpu_class,omitempty" example:"l4-3q"`
	// Window has no "total" here on purpose (decided 10.11.2026): the budget tree gives amounts per window only, never one for a project's whole term; a project's managers may still set "total" on budgets of their own (Budget.Window).
	Window string  `json:"window" example:"30d" enums:"24h,7d,30d"`
	Amount float64 `json:"amount" example:"500"`
}

// TreeProject is what the budget tree (resource-management-api) says about one of its projects. It owns these fields; the project's managers keep the rest (shares per person, shorter windows, profiles, images).
type TreeProject struct {
	Name        string         `json:"name" example:"Machine Learning WWI23SEB"`
	Members     []Member       `json:"members"`
	EndsAt      *time.Time     `json:"ends_at,omitempty"`
	Budgets     []TreeBudget   `json:"budgets"`
	GPUsByClass map[string]int `json:"gpus_by_class"`
	LLMMTokens  int            `json:"llm_mtokens"`
	// LLMRPM and LLMTPM are the project's requests and tokens per minute, for all its members together; 0 = not set (the configured default then).
	LLMRPM int `json:"llm_rpm" example:"120"`
	LLMTPM int `json:"llm_tpm" example:"400000"`
	// LLMModels are model groups the project was granted on top of the base models every project has.
	LLMModels []string `json:"llm_models" example:"code,all-proxy-models"`
	// StorageGB is the project's workspace storage (homes and shared folder together); 0 = none.
	StorageGB int `json:"storage_gb" example:"50"`
	// DeleteAt is the day the tree deletes the project (its end plus a grace period), for the warnings; nil = not planned.
	DeleteAt *time.Time `json:"delete_at,omitempty"`
	// Workspaces tells whether the project holds anything of the tree's area workspaces; one with LLM tokens only is no workspace project (docs/bauplan.md 8.14).
	Workspaces bool `json:"workspaces"`
	// Profiles are the server types the tree grants the project (availabilities ws-profile-<slug>, from its budgets); then only these, and nobody changes them here. Nil = a tree from before: the project keeps the profiles it has here.
	Profiles *[]string `json:"profiles,omitempty" example:"cpu,cpu-gpukernel"`
	// Release are the release times of the budget the project draws from: the most the project may choose (release.go). Nil = a tree from before: admins set them here.
	Release *Release `json:"release,omitempty"`
	// WorkspaceScratchGB is the local storage (GB) the project's servers and GPU kernels may write outside the home: the smallest value of the budgets above it; 0 = none set, the default applies (scratch.go). The tree owns it.
	WorkspaceScratchGB int `json:"workspace_scratch_gb" example:"5"`
	// BatchPriority is how the project's batch jobs run: "guaranteed" or "preemptible" (empty = preemptible), the strictest value of the budgets above it. The tree owns it.
	BatchPriority string `json:"batch_priority,omitempty" example:"preemptible" enums:"preemptible,guaranteed"`
	// BatchJobs are the batch jobs the budgets above the project allow, the strictest values along its chain; {0, 0} where they have none. They replace the project's own (Limits.JobsPerPerson, Limits.JobMaxHours) and nobody changes them here. Nil = a tree from before: the admins decide here.
	BatchJobs *TreeJobs `json:"batch_jobs,omitempty"`
}

// TreeJobs are the batch jobs a budget allows: how many a person may have running and waiting at the same time (0 = no batch jobs) and how long one may run at the latest, in hours (at most MaxJobHours).
type TreeJobs struct {
	JobsPerPerson int     `json:"jobs_per_person" example:"2"`
	MaxHours      float64 `json:"max_hours" example:"4"`
}

// TreeUse is a tree budget with what the project used of it in the current window.
type TreeUse struct {
	TreeBudget
	Used float64 `json:"used"`
}

// TreeStatus is a tree-managed project as the tree sees it: where it is (slug) and what it used. Used is empty while no usage is booked here (development without the collector): nothing measured, not nothing used. A project with LLM tokens also reports its pool there: unit llm_mtokens, window 30d, amount = its tokens, used = what its members spent of the pool in LiteLLM's current window (0 before the pool's team exists); missing when LiteLLM could not be asked. A project with storage reports it as unit storage_gb without a window, used = GiB in its volume at the last hourly report; missing before the first one.
type TreeStatus struct {
	Node string    `json:"node" example:"p_7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
	Slug string    `json:"slug" example:"t-7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
	Used []TreeUse `json:"used"`
}

var slugUnsafe = regexp.MustCompile(`[^a-z0-9-]+`)

// treeSlug is the slug a tree node's project gets: "t-" and the node id without its kind prefix, made slug-safe.
func treeSlug(node string) string {
	id := strings.ToLower(node)
	if i := strings.Index(id, "_"); i >= 0 && i <= 2 {
		id = id[i+1:]
	}
	id = strings.Trim(slugUnsafe.ReplaceAllString(id, "-"), "-")
	if len(id) > 38 {
		id = strings.TrimRight(id[:38], "-")
	}
	return "t-" + id
}

// byNode finds the project of a tree node.
func (s *Service) byNode(ctx context.Context, node string) (Project, bool, error) {
	list, err := s.store.List(ctx)
	if err != nil {
		return Project{}, false, err
	}
	for _, p := range list {
		if p.TreeNode == node {
			return p, true, nil
		}
	}
	return Project{}, false, nil
}

// grantedClasses are the GPU classes the tree gives the project anything of.
func grantedClasses(tp TreeProject) []string {
	var out []string
	for _, b := range tp.Budgets {
		// A budget the tree sends grants its class; amount 0 is a share without a cap.
		if b.Unit == "gpu_hours" && b.GPUClass != "" && !slices.Contains(out, b.GPUClass) {
			out = append(out, b.GPUClass)
		}
	}
	for c, n := range tp.GPUsByClass {
		if n > 0 && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out
}

// UpsertFromTree creates or updates the project of a tree node with what the tree says. A new project gets every profile it can use and moderate limits per person, which its managers may change.
func (s *Service) UpsertFromTree(ctx context.Context, node string, tp TreeProject) (TreeStatus, error) {
	st, _, err := s.UpsertTreeProject(ctx, node, tp)
	return st, err
}

// UpsertTreeProject is UpsertFromTree and also reports whether the project was written (new, or something of it changed), true even when only reading its status afterwards failed. The tree sends every project on each of its passes (every 5 minutes); only a written one is news for the budget sync.
func (s *Service) UpsertTreeProject(ctx context.Context, node string, tp TreeProject) (TreeStatus, bool, error) {
	if strings.TrimSpace(node) == "" {
		return TreeStatus{}, false, invalid("Knoten fehlt.", "The node is missing.")
	}
	cur, exists, err := s.byNode(ctx, node)
	if err != nil {
		return TreeStatus{}, false, err
	}
	classes := grantedClasses(tp)
	p := cur
	if !exists {
		p = Project{Slug: treeSlug(node), TreeNode: node, CreatedBy: "tree",
			Limits: Limits{ServersPerPerson: 2, CPUPerPerson: 4, RAMGBPerPerson: 16}}
	}
	if tp.Profiles != nil {
		// The tree decides the server types: exactly the ones its budgets grant.
		p.Profiles, p.TreeProfiles = s.knownProfiles(*tp.Profiles), true
		if p.Profiles == nil {
			p.Profiles = []string{}
		}
	} else if len(classes) > 0 && len(p.GPUClasses) == 0 {
		// The first GPUs granted bring the GPU profiles, whether the project is new or grew.
		for _, pr := range s.cfg.Profiles {
			if pr.GPU && !slices.Contains(p.Profiles, pr.Slug) {
				p.Profiles = append(p.Profiles, pr.Slug)
			}
		}
	}
	if !exists && tp.Profiles == nil {
		for _, pr := range s.cfg.Profiles {
			if !pr.GPU && !slices.Contains(p.Profiles, pr.Slug) {
				p.Profiles = append(p.Profiles, pr.Slug)
			}
		}
	}
	if len(classes) > 0 && p.Limits.GPUsPerPerson == 0 {
		p.Limits.GPUsPerPerson = 1
	}
	p.Name, p.Members, p.EndsAt = tp.Name, slices.Clone(tp.Members), tp.EndsAt
	p.GPUClasses, p.GPUsByClass, p.LLMMTokens = classes, maps.Clone(tp.GPUsByClass), tp.LLMMTokens
	if tp.Release != nil {
		// The budget's release times decide what the project may choose; its own choice stays and is capped where it is used (resolve).
		p.ReleaseMax, p.TreeRelease = releaseFromTree(*tp.Release, p), true
	}
	p.LLMRPM, p.LLMTPM, p.LLMModels = tp.LLMRPM, tp.LLMTPM, cleanModels(tp.LLMModels)
	p.StorageGB = max(tp.StorageGB, 0)
	p.ScratchGB = s.scratchFromTree(tp.WorkspaceScratchGB)
	p.BatchPriority = batchPriorityFromTree(tp.BatchPriority)
	if tp.BatchJobs != nil {
		p.Limits.JobsPerPerson, p.Limits.JobMaxHours = jobsFromTree(*tp.BatchJobs)
		p.TreeJobs = true
	} else {
		// A tree from before batch jobs in budgets: the values stay and are the admins'.
		p.TreeJobs = false
	}
	p.DeleteAt = tp.DeleteAt
	p.NoWorkspaces = !tp.Workspaces
	budgets := slices.DeleteFunc(slices.Clone(p.Budgets), func(b Budget) bool { return b.Tree })
	for _, b := range tp.Budgets {
		if !windows[b.Window].tree {
			return TreeStatus{}, false, invalid("Budget aus dem Baum mit Fenster %q: der Budgetbaum vergibt Mengen je %s.", "Budget from the tree with window %q: the budget tree grants amounts per %s.", b.Window, strings.Join(treeWindows, ", "))
		}
		budgets = append(budgets, Budget{Unit: b.Unit, GPUClass: b.GPUClass, Window: b.Window, Amount: b.Amount, Tree: true})
	}
	p.Budgets = budgets
	if err := s.validate(&p); err != nil {
		return TreeStatus{}, false, err
	}
	p.UpdatedBy = "tree"
	if exists && sameContent(p, cur) {
		// The tree sends every project on each pass; an unchanged one is not written, so its version (UpdatedAt) stays and a manager editing it meanwhile is not refused for nothing (Update, ErrConflict).
		st, err := s.treeStatus(ctx, cur)
		return st, false, err
	}
	if exists {
		err = s.store.Update(ctx, &p)
	} else {
		p.StorageBackend = s.cfg.StorageBackendDefault
		err = s.store.Create(ctx, &p)
	}
	if err != nil {
		return TreeStatus{}, false, err
	}
	st, err := s.treeStatus(ctx, p)
	return st, true, err
}

// DeleteFromTree removes the project of a tree node; ErrNotFound when there is none. Its usage stays booked.
func (s *Service) DeleteFromTree(ctx context.Context, node string) error {
	p, ok, err := s.byNode(ctx, node)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	if err := s.store.Delete(ctx, p.Slug); err != nil {
		return err
	}
	s.forgetBuilds(ctx, p.Slug)
	return nil
}

// TreeProjects lists every tree-managed project with what it used of its tree budgets in the current windows.
func (s *Service) TreeProjects(ctx context.Context) ([]TreeStatus, error) {
	list, err := s.store.List(ctx)
	if err != nil {
		return nil, err
	}
	out := []TreeStatus{}
	list = slices.DeleteFunc(list, func(p Project) bool { return !p.Managed() })
	used, known := s.llmUsed(ctx, list)
	for _, p := range list {
		st, err := s.treeStatusWith(ctx, p, used, known)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

func (s *Service) treeStatus(ctx context.Context, p Project) (TreeStatus, error) {
	used, ok := s.llmUsed(ctx, []Project{p})
	return s.treeStatusWith(ctx, p, used, ok)
}

func (s *Service) treeStatusWith(ctx context.Context, p Project, llmUsed map[string]float64, llmKnown bool) (TreeStatus, error) {
	st := TreeStatus{Node: p.TreeNode, Slug: p.Slug, Used: []TreeUse{}}
	statuses, err := s.BudgetStatus(ctx, p, "")
	if err != nil {
		return TreeStatus{}, err
	}
	for _, b := range statuses {
		if b.Tree {
			st.Used = append(st.Used, TreeUse{TreeBudget: TreeBudget{Unit: b.Unit, GPUClass: b.GPUClass, Window: b.Window, Amount: b.Amount}, Used: b.Used})
		}
	}
	if p.LLMMTokens > 0 && llmKnown {
		st.Used = append(st.Used, TreeUse{TreeBudget: TreeBudget{Unit: "llm_mtokens", Window: LLMWindow, Amount: float64(p.LLMMTokens)}, Used: llmUsed[p.Slug]})
	}
	if p.StorageGB > 0 {
		if used, ok := s.storageUsed(p.Slug); ok {
			st.Used = append(st.Used, TreeUse{TreeBudget: TreeBudget{Unit: "storage_gb", Amount: float64(p.StorageGB)}, Used: used})
		}
	}
	return st, nil
}

// llmUsed asks for the used LLM tokens of the projects that have any; false when that is not possible (no LiteLLM here, or it did not answer).
func (s *Service) llmUsed(ctx context.Context, list []Project) (map[string]float64, bool) {
	var slugs []string
	for _, p := range list {
		if p.LLMMTokens > 0 {
			slugs = append(slugs, p.Slug)
		}
	}
	if s.llm == nil {
		return nil, false
	}
	if len(slugs) == 0 {
		return map[string]float64{}, true
	}
	used, err := s.llm(ctx, slugs)
	if err != nil {
		return nil, false
	}
	return used, true
}

// cleanModels trims, drops empty entries, sorts and de-duplicates model names.
func cleanModels(in []string) []string {
	out := []string{}
	for _, m := range in {
		if m = strings.TrimSpace(m); m != "" {
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// keepTreeFields puts back everything UpsertFromTree sets on every call into a project a person changed, whoever it is: members, end and deletion day, whether it has workspaces at all, the tree's budgets, GPU classes and GPUs per class, the LLM tokens, rate limits and models, the storage and the local storage per workspace, the batch priority, name and the node, and the budget's release times and batch jobs once the tree sends them. Limits per person and profiles the tree only presets; they are the admins' (Update keeps them from managers).
func keepTreeFields(p *Project, cur Project) {
	p.TreeNode, p.Name, p.Members, p.EndsAt = cur.TreeNode, cur.Name, cur.Members, cur.EndsAt
	p.GPUClasses, p.GPUsByClass, p.LLMMTokens = cur.GPUClasses, cur.GPUsByClass, cur.LLMMTokens
	p.LLMRPM, p.LLMTPM, p.LLMModels = cur.LLMRPM, cur.LLMTPM, cur.LLMModels
	p.StorageGB, p.ScratchGB, p.BatchPriority = cur.StorageGB, cur.ScratchGB, cur.BatchPriority
	p.DeleteAt = cur.DeleteAt
	p.NoWorkspaces = cur.NoWorkspaces
	if cur.TreeProfiles {
		p.Profiles, p.TreeProfiles = cur.Profiles, true
	}
	if cur.TreeRelease {
		p.ReleaseMax, p.TreeRelease = cur.ReleaseMax, true
	}
	p.TreeJobs = cur.TreeJobs
	if cur.TreeJobs {
		p.Limits.JobsPerPerson, p.Limits.JobMaxHours = cur.Limits.JobsPerPerson, cur.Limits.JobMaxHours
	}
	own := slices.DeleteFunc(slices.Clone(p.Budgets), func(b Budget) bool { return b.Tree })
	for _, b := range cur.Budgets {
		if b.Tree {
			own = append(own, b)
		}
	}
	p.Budgets = own
}

// withinTree refuses a manager's budget larger than what the tree gives the project of the same unit and class: a share per person or a shorter window can only narrow it.
func withinTree(p Project) error {
	for _, b := range p.Budgets {
		if b.Tree {
			continue
		}
		for _, t := range p.Budgets {
			if t.Tree && t.Unit == b.Unit && t.GPUClass == b.GPUClass && b.Amount > t.Amount {
				return refuse("Budget %s ist größer als die %s, die das Projekt aus dem Budgetbaum hat.", "Budget %s is larger than the %s the project has from the budget tree.", describe(b), num(t.Amount))
			}
		}
	}
	return nil
}

// LLMWindow is the window of a project's LLM tokens; its pool (a LiteLLM team) resets after it.
const LLMWindow = usage.LLMWindow

// LLMPool is a project's pool of LLM tokens, shared by its members: the tokens per 30 days it has now, 0 once it ended, and the project's own rate limits (0 = not set) and extra models, as the tree sent them.
type LLMPool struct {
	Slug    string
	Name    string
	MTokens int
	RPM     int
	TPM     int
	Models  []string
}

func (s *Service) poolOf(p Project) LLMPool {
	n := p.LLMMTokens
	if n < 0 || !p.Active(s.now()) {
		n = 0
	}
	return LLMPool{Slug: p.Slug, Name: p.Name, MTokens: n, RPM: p.LLMRPM, TPM: p.LLMTPM, Models: slices.Clone(p.LLMModels)}
}

// LLMPools lists the pool of every project, with 0 tokens for those that ended or have none: what the LiteLLM teams are kept in step with.
func (s *Service) LLMPools(ctx context.Context) ([]LLMPool, error) {
	list, err := s.store.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]LLMPool, 0, len(list))
	for _, p := range list {
		out = append(out, s.poolOf(p))
	}
	return out, nil
}

// LLMPoolOfNode is the pool of the tree node's project (0 tokens once it ended or when it has none), for an app's key (POST /v1/apps/{app}/key); false when no project here belongs to the node.
func (s *Service) LLMPoolOfNode(ctx context.Context, node string) (LLMPool, bool, error) {
	p, found, err := s.byNode(ctx, node)
	if err != nil || !found {
		return LLMPool{}, false, err
	}
	return s.poolOf(p), true, nil
}

// LLMPoolsFor lists the pools a person may draw from: active projects with LLM tokens they belong to, directly or through a group, sorted by name and then slug.
func (s *Service) LLMPoolsFor(ctx context.Context, tokens []string) ([]LLMPool, error) {
	list, err := s.store.List(ctx)
	if err != nil {
		return nil, err
	}
	out := []LLMPool{}
	for _, p := range list {
		if pool := s.poolOf(p); pool.MTokens > 0 && p.RoleOf(tokens) != "" {
			out = append(out, pool)
		}
	}
	slices.SortFunc(out, func(a, b LLMPool) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.Slug, b.Slug)
	})
	return out, nil
}

// LLMUsed tells how many million LLM tokens each of the given projects used of its pool in the current window; a project whose pool has no team yet is missing (0).
type LLMUsed func(ctx context.Context, slugs []string) (map[string]float64, error)

// SetLLMUsed lets the tree status report the LLM pools.
func (s *Service) SetLLMUsed(f LLMUsed) { s.llm = f }

// sameContent tells whether two states of a project say the same, apart from who wrote them and when: compared as the API shows them (empty lists as lists), the days in UTC, since the database may hand them back in another zone.
func sameContent(a, b Project) bool {
	norm := func(p Project) []byte {
		p = p.withLists()
		p.UpdatedBy, p.UpdatedAt, p.CreatedAt = "", time.Time{}, time.Time{}
		for _, t := range []**time.Time{&p.EndsAt, &p.DeleteAt} {
			if *t != nil {
				u := (*t).UTC()
				*t = &u
			}
		}
		out, err := json.Marshal(p)
		if err != nil {
			return nil
		}
		return out
	}
	x, y := norm(a), norm(b)
	return x != nil && bytes.Equal(x, y)
}

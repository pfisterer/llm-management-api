package workspace

// Projects on the fileserver (aiaas-deployment docs/plan-fileserver-smb.md), where every project's workspace storage is: a Samba fileserver keeps every home, shared folder and group folder as a directory with its own XFS quota, and every server, job and files pod mounts only its own areas with a Samba user of its own (gpu fileserver.go). This file decides what the fileserver should hold (FileserverProjects) and books what it reports (SetFileserverUsage); the limits are those of quotas.go, the group folder plan that of group_dirs.go.

import (
	"context"
	"math"
	"slices"
	"strings"

	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver"
)

// BackendSMB is where every project's workspace storage is (Project.StorageBackend): the fileserver. The JuiceFS volumes (juicefs) are gone since 16.12.2026.
const BackendSMB = "smb"

// SetStorageBackend sets a project's storage switch; the fileserver (BackendSMB) is the only storage there is. Admins only.
func (s *Service) SetStorageBackend(ctx context.Context, slug, backend, by string) (Project, error) {
	if backend != BackendSMB {
		return Project{}, refuse("Speicher: nur smb.", "Storage: only smb.")
	}
	return s.store.Modify(ctx, slug, func(p *Project) error {
		p.StorageBackend = backend
		p.UpdatedBy = by
		return nil
	})
}

// FileserverProjects is what the fileserver should hold for the projects on it: the project's size as the limit of all its directories together (the agent's group quota), every known home (members named as people and who used the project, as in QuotaPlanFor) with the project's home limit (none for managers), the shared folder and every group's folder (also an archived one: the managers still read it) with their limits; 0 = no limit, the directory is still counted. A project without storage or ended has none.
func (s *Service) FileserverProjects(ctx context.Context, used map[string][]string, home func(ctx context.Context, email string) Home) ([]fileserver.Project, error) {
	list, err := s.store.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []fileserver.Project
	now := s.now()
	for _, p := range list {
		if p.StorageGB <= 0 || !p.Active(now) {
			continue
		}
		fp := fileserver.Project{Slug: p.Slug, LimitGiB: p.StorageGB}
		seen := map[string]bool{}
		var homes []Home
		people := slices.Clone(used[p.Slug])
		for _, m := range p.Members {
			if email, ok := strings.CutPrefix(m.Token, "user:"); ok {
				people = append(people, email)
			}
		}
		for _, e := range people {
			e = strings.ToLower(strings.TrimSpace(e))
			if e == "" || seen[e] {
				continue
			}
			seen[e] = true
			homes = append(homes, home(ctx, e))
		}
		limit := p.HomeLimitGB(len(homes))
		dirs := map[string]bool{}
		add := func(d fileserver.Dir) {
			if fileserver.ValidDir(d.Path) && !dirs[d.Path] {
				dirs[d.Path] = true
				fp.Dirs = append(fp.Dirs, d)
			}
		}
		for _, h := range homes {
			gib := limit
			if p.RoleOf(h.Tokens) == RoleManager {
				gib = 0
			}
			add(fileserver.Dir{Path: fileserver.HomeDir(p.Slug, h.Dir), LimitGiB: gib})
		}
		shared := 0
		if p.StorageProjectGB > 0 {
			shared = min(p.StorageProjectGB, p.StorageGB)
		}
		add(fileserver.Dir{Path: fileserver.SharedDir(p.Slug), LimitGiB: shared})
		for _, g := range p.Groups {
			gib := 0
			if g.StorageGB > 0 {
				gib = min(g.StorageGB, p.StorageGB)
			}
			add(fileserver.Dir{Path: fileserver.GroupDir(p.Slug, g.ID), LimitGiB: gib})
		}
		slices.SortFunc(fp.Dirs, func(a, b fileserver.Dir) int { return strings.Compare(a.Path, b.Path) })
		out = append(out, fp)
	}
	return out, nil
}

// SetFileserverUsage books the agent's answer (used bytes per directory): the projects' totals for the storage view, the tree and the usage books, the group folders' sizes for the managers, and answers the group folder plan for them (GroupDirPlan: "remove <path>" or "would-remove <path>"). It returns the projects' totals in GiB by volume name (ws-<slug>), for usage.HomeRows.
func (s *Service) SetFileserverUsage(ctx context.Context, usage map[string]int64, remove bool) (map[string]float64, []string, error) {
	list, err := s.store.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	quota := map[string]int{}
	for _, p := range list {
		quota[StoragePVCPrefix+p.Slug] = p.StorageGB
	}
	totals := map[string]float64{}
	var groups []GroupDir
	for dir, b := range usage {
		vol, _, ok := strings.Cut(dir, "/")
		if !ok || !strings.HasPrefix(vol, StoragePVCPrefix) {
			continue
		}
		gib := float64(b) / (1 << 30)
		totals[vol] += gib
		if _, _, ok := splitGroupDir(dir); ok {
			groups = append(groups, GroupDir{Path: dir, UsedGiB: math.Round(gib*100) / 100})
		}
	}
	var dirs []StorageDir
	for vol, gib := range totals {
		dirs = append(dirs, StorageDir{Dir: vol, UsedGiB: math.Round(gib*1000) / 1000, QuotaGiB: float64(quota[vol]), Backend: BackendSMB})
	}
	slices.SortFunc(dirs, func(a, b StorageDir) int { return strings.Compare(a.Dir, b.Dir) })
	now := s.now()
	s.storage.mu.Lock()
	s.storage.fsDirs, s.storage.fsAt = dirs, now
	s.storage.groups = slices.Clone(groups)
	s.storage.mu.Unlock()
	_ = s.saveReport(ctx, "fsdirs", dirs, now)
	_ = s.saveReport(ctx, "groups", groups, now)
	return totals, GroupDirPlan(list, groups, remove, now), nil
}

// FileserverOrphans are the projects the fileserver holds data of (by the agent's usage answer) whose project has been gone for StorageGrace: to remove from the fileserver (their directory ws-<slug>).
func (s *Service) FileserverOrphans(ctx context.Context, usage map[string]int64) ([]string, error) {
	seen := map[string]bool{}
	var vols []StorageVolume
	for dir := range usage {
		vol, _, _ := strings.Cut(dir, "/")
		if seen[vol] || !strings.HasPrefix(vol, StoragePVCPrefix) {
			continue
		}
		seen[vol] = true
		vols = append(vols, StorageVolume{Dir: vol, Project: strings.TrimPrefix(vol, StoragePVCPrefix)})
	}
	gone, err := s.orphans(ctx, vols)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(gone))
	for _, v := range gone {
		out = append(out, v.Dir)
	}
	return out, nil
}

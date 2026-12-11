package workspace

// Projects on the fileserver (aiaas-deployment docs/plan-fileserver-smb.md): instead of one JuiceFS volume per project, a Samba fileserver keeps every home, shared folder and group folder as a directory with its own XFS quota, and every server, job and files pod mounts only its own areas with a Samba user of its own (gpu fileserver.go). This file decides what the fileserver should hold (FileserverProjects) and books what it reports (SetFileserverUsage); the same limits as on JuiceFS (quotas.go), the same group folder plan (group_dirs.go).

import (
	"context"
	"math"
	"slices"
	"strings"

	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver"
)

// Where a project's workspace storage is (Project.StorageBackend).
const (
	BackendJuiceFS = "juicefs"
	BackendSMB     = "smb"
)

// Backend is the project's storage: BackendSMB or BackendJuiceFS (also for empty).
func (p Project) Backend() string {
	if p.StorageBackend == BackendSMB {
		return BackendSMB
	}
	return BackendJuiceFS
}

// SetStorageBackend moves a project's storage to another backend: only the switch, the data must be there already (aiaas-deployment, the move job). Admins only.
func (s *Service) SetStorageBackend(ctx context.Context, slug, backend, by string) (Project, error) {
	if backend != BackendJuiceFS && backend != BackendSMB {
		return Project{}, refuse("Speicher: juicefs oder smb.", "Storage: juicefs or smb.")
	}
	return s.store.Modify(ctx, slug, func(p *Project) error {
		p.StorageBackend = backend
		if backend == BackendJuiceFS {
			p.StorageBackend = ""
		}
		p.UpdatedBy = by
		return nil
	})
}

// FileserverProjects is what the fileserver should hold for the projects on it: the project's size as the limit of all its directories together (the agent's group quota), every known home (members named as people and who used the project, as in QuotaPlanFor) with the project's home limit (none for managers), the shared folder and every group's folder (also an archived one: the managers still read it) with their limits; 0 = no limit, the directory is still counted. A project without storage, ended or on JuiceFS has none.
func (s *Service) FileserverProjects(ctx context.Context, used map[string][]string, home func(ctx context.Context, email string) Home) ([]fileserver.Project, error) {
	list, err := s.store.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []fileserver.Project
	now := s.now()
	for _, p := range list {
		if p.Backend() != BackendSMB || p.StorageGB <= 0 || !p.Active(now) {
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

// SetFileserverUsage books the agent's answer (used bytes per directory): the projects' totals for the storage view, the tree and the usage books (like the JuiceFS job's volumes), the group folders' sizes for the managers, and answers the group folder plan for them (GroupDirPlan: "remove <path>" or "would-remove <path>"). It returns the projects' totals in GiB by volume name (ws-<slug>), for usage.HomeRows.
func (s *Service) SetFileserverUsage(ctx context.Context, usage map[string]int64, remove bool) (map[string]float64, []string, error) {
	list, err := s.store.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	quota := map[string]int{}
	onFS := map[string]bool{}
	for _, p := range list {
		quota[StoragePVCPrefix+p.Slug] = p.StorageGB
		if p.Backend() == BackendSMB {
			onFS[p.Slug] = true
		}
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
	// The group folders of the fileserver's projects replace theirs in the listing; the JuiceFS job's stay.
	kept := slices.DeleteFunc(slices.Clone(s.storage.groups), func(g GroupDir) bool {
		slug, _, ok := splitGroupDir(g.Path)
		return ok && onFS[slug]
	})
	s.storage.groups = append(kept, groups...)
	all := slices.Clone(s.storage.groups)
	s.storage.mu.Unlock()
	_ = s.saveReport(ctx, "fsdirs", dirs, now)
	_ = s.saveReport(ctx, "groups", all, now)
	return totals, GroupDirPlan(list, groups, remove, now), nil
}

// FileserverOrphans are the projects the fileserver holds data of (by the agent's usage answer) whose project has been gone for StorageGrace: to remove from the fileserver, like the JuiceFS volumes of Orphans. The same bookkeeping of first misses.
func (s *Service) FileserverOrphans(ctx context.Context, usage map[string]int64) ([]string, error) {
	seen := map[string]bool{}
	var vols []StorageVolume
	for dir := range usage {
		vol, _, _ := strings.Cut(dir, "/")
		if seen[vol] || !strings.HasPrefix(vol, StoragePVCPrefix) {
			continue
		}
		seen[vol] = true
		vols = append(vols, StorageVolume{PVC: "fs:" + vol, Project: strings.TrimPrefix(vol, StoragePVCPrefix)})
	}
	gone, err := s.orphans(ctx, vols, "fs:")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(gone))
	for _, v := range gone {
		out = append(out, strings.TrimPrefix(v.PVC, "fs:"))
	}
	return out, nil
}

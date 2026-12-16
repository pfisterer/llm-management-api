package workspace

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"
)

// Workspace storage: every project with storage has one directory ws-<slug> on the fileserver (fileserver.go), limited to the project's size. Inside it homes/<person> is a member's home in that project, project-shared the folder all members share (~/dhbw/project) and groups/<id> a group's (~/dhbw/groups/<name>). The fileserver's agent creates the directories from the state this service pushes, reports what they use, and removes the directory once the project has been gone for StorageGrace (FileserverOrphans).

// StoragePVCPrefix is the name of a project's directory on the fileserver before its slug (once the name of its JuiceFS volume, PVC ws-<slug>).
const StoragePVCPrefix = "ws-"

// StorageDir is a project's directory on the fileserver with its used space and limit.
type StorageDir struct {
	Dir      string  `json:"dir" example:"ws-t-7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
	Project  string  `json:"project,omitempty" example:"t-7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
	Name     string  `json:"name,omitempty" example:"Lab/AI-Testprojekt"`
	UsedGiB  float64 `json:"used_gib" example:"1.7"`
	QuotaGiB float64 `json:"quota_gib" example:"10"` // 0 = no quota
	// Backend is where the directory is: BackendSMB, the fileserver (SetFileserverUsage).
	Backend string `json:"backend,omitempty" example:"smb"`
}

// StorageReport is what the admins see of the workspace storage: the projects' directories on the fileserver by size, with the time the agent's usage was last booked (every 15 minutes).
type StorageReport struct {
	DirsAt  *time.Time   `json:"dirs_at,omitempty"`
	Dirs    []StorageDir `json:"dirs"`
	UsedGiB float64      `json:"used_gib"`
}

// storageState is the fileserver's last usage report, kept in memory and, with a database, there too (LoadStorage).
type storageState struct {
	mu sync.Mutex
	// fsDirs are the projects on the fileserver with their used space, from the agent's last answer (SetFileserverUsage); fsAt when.
	fsDirs []StorageDir
	fsAt   time.Time
	// groups are the group folders of the last answer (SetFileserverUsage, group_dirs.go).
	groups []GroupDir
	// missing are project directories whose project was not found in the last pass, with the time it was first missed.
	missing map[string]time.Time
}

func (s *Service) saveReport(ctx context.Context, kind string, v any, at time.Time) error {
	rs, ok := s.store.(ReportStore)
	if !ok {
		return nil
	}
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return rs.SaveReport(ctx, kind, string(body), at)
}

// LoadStorage brings back the last storage reports after a restart; without a database there are none. The reports of the JuiceFS job (dirs, valkey) are no longer read.
func (s *Service) LoadStorage(ctx context.Context) error {
	rs, ok := s.store.(ReportStore)
	if !ok {
		return nil
	}
	reports, err := rs.LoadReports(ctx)
	if err != nil {
		return err
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if r, ok := reports["fsdirs"]; ok {
		var dirs []StorageDir
		if json.Unmarshal([]byte(r.Body), &dirs) == nil {
			s.storage.fsDirs, s.storage.fsAt = dirs, r.At
		}
	}
	if r, ok := reports["groups"]; ok {
		s.loadGroupDirs(r)
	}
	return nil
}

// storageUsed is the used space of a project's directory in GiB from the last report; false while none is known.
func (s *Service) storageUsed(slug string) (float64, bool) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	for _, d := range s.storage.fsDirs {
		if d.Dir == StoragePVCPrefix+slug {
			return d.UsedGiB, true
		}
	}
	return 0, false
}

// StorageReport lists the reported directories, largest first, with the project each belongs to.
func (s *Service) StorageReport(ctx context.Context) (StorageReport, error) {
	list, err := s.store.List(ctx)
	if err != nil {
		return StorageReport{}, err
	}
	names := map[string]string{}
	for _, p := range list {
		names[p.Slug] = p.Name
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	r := StorageReport{Dirs: []StorageDir{}}
	if !s.storage.fsAt.IsZero() {
		at := s.storage.fsAt
		r.DirsAt = &at
	}
	for _, d := range s.storage.fsDirs {
		if slug, ok := strings.CutPrefix(d.Dir, StoragePVCPrefix); ok {
			d.Project, d.Name = slug, names[slug]
		}
		r.UsedGiB += d.UsedGiB
		r.Dirs = append(r.Dirs, d)
	}
	slices.SortFunc(r.Dirs, func(a, b StorageDir) int {
		if a.UsedGiB != b.UsedGiB {
			if a.UsedGiB > b.UsedGiB {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Dir, b.Dir)
	})
	return r, nil
}

// StorageVolume is a project's directory on the fileserver (ws-<slug>) as the agent reported it.
type StorageVolume struct {
	Dir     string
	Project string
}

// StorageGrace is how long a directory's project must be missing before the directory is removed: at the earliest on the second pass that misses it (the fileserver's usage is booked every 15 minutes), so a project list that is briefly wrong never removes anything.
const StorageGrace = 9 * time.Minute

// orphans are the directories to remove now: those whose project has been gone for StorageGrace. A directory whose project exists again is forgotten. Errors reading the projects remove nothing.
func (s *Service) orphans(ctx context.Context, volumes []StorageVolume) ([]StorageVolume, error) {
	list, err := s.store.List(ctx)
	if err != nil {
		return nil, err
	}
	exists := map[string]bool{}
	for _, p := range list {
		exists[p.Slug] = true
	}
	now := s.now()
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.missing == nil {
		s.storage.missing = map[string]time.Time{}
	}
	seen := map[string]bool{}
	var out []StorageVolume
	for _, v := range volumes {
		seen[v.Dir] = true
		if v.Project == "" || exists[v.Project] {
			delete(s.storage.missing, v.Dir)
			continue
		}
		first, ok := s.storage.missing[v.Dir]
		if !ok {
			s.storage.missing[v.Dir] = now
			continue
		}
		if now.Sub(first) >= StorageGrace {
			out = append(out, v)
		}
	}
	for dir := range s.storage.missing {
		if !seen[dir] {
			delete(s.storage.missing, dir)
		}
	}
	return out, nil
}

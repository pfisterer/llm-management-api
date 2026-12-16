package workspace

// Removed groups lose their folder (decided 17.11.2026): a group the managers remove (not archive) is gone from the project, and its folder groups/<id> in the project's directory on the fileserver is deleted with everything in it. The fileserver's agent reports every ws-<slug>/groups/<id> with its used space (SetFileserverUsage); GroupDirPlan answers which of them to remove, and the fileserver loop (internal/fileserver.go) has the agent remove them. The report also gives the size of each group folder, which the managers see before removing a group.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"time"
)

// GroupDir is a group's folder in a project's directory as the fileserver's agent reported it: Path is ws-<slug>/groups/<id> (no leading slash), UsedGiB its used space.
type GroupDir struct {
	Path    string  `json:"path"`
	UsedGiB float64 `json:"used_gib"`
}

// groupDirPath is the only form of path the plan ever names: a group folder directly below a project's directory, the id as a group gets it (newGroupID). Never the volume, its shared folder or the homes.
var groupDirPath = regexp.MustCompile(`^` + StoragePVCPrefix + `([a-z0-9]([a-z0-9-]*[a-z0-9])?)/` + GroupsDir + `/([0-9a-f]{8})$`)

// splitGroupDir is the project's slug and the group's id of a group folder's path; false for any other path.
func splitGroupDir(path string) (slug, id string, ok bool) {
	m := groupDirPath.FindStringSubmatch(path)
	if m == nil {
		return "", "", false
	}
	return m[1], m[3], true
}

// GroupDirPlan is what happens to the group folders the fileserver reported: "remove <path>" for the folder of a group its project no longer has (an archived group is still the project's and keeps its folder), or "would-remove <path>" instead while removal is switched off (WORKSPACE_GROUP_DIRS_REMOVE, so the first runs only show what would go). Nothing for a folder whose project is unknown (its directory goes with the project, never here), ended (its managers can no longer see or undo anything), or without storage; nothing for anything but ws-<slug>/groups/<id>.
func GroupDirPlan(projects []Project, dirs []GroupDir, remove bool, now time.Time) []string {
	bySlug := map[string]Project{}
	for _, p := range projects {
		bySlug[p.Slug] = p
	}
	verb := "would-remove"
	if remove {
		verb = "remove"
	}
	var plan []string
	seen := map[string]bool{}
	for _, d := range dirs {
		slug, id, ok := splitGroupDir(d.Path)
		if !ok || seen[d.Path] {
			continue
		}
		seen[d.Path] = true
		p, known := bySlug[slug]
		if !known || !p.Active(now) || p.StorageGB <= 0 {
			continue
		}
		if slices.ContainsFunc(p.Groups, func(g Group) bool { return g.ID == id }) {
			continue
		}
		plan = append(plan, fmt.Sprintf("%s %s", verb, d.Path))
	}
	sort.Strings(plan)
	return plan
}

// loadGroupDirs brings back the last report of the group folders after a restart (LoadStorage).
func (s *Service) loadGroupDirs(r storageReport) {
	var dirs []GroupDir
	if json.Unmarshal([]byte(r.Body), &dirs) == nil {
		s.storage.groups = dirs
	}
}

// groupUsedGiB is the used space of a group's folder from the last report; false while it is not known (no report yet, or the folder does not exist yet).
func (s *Service) groupUsedGiB(slug, id string) (float64, bool) {
	path := StoragePVCPrefix + slug + "/" + GroupsDir + "/" + id
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	for _, d := range s.storage.groups {
		if d.Path == path {
			return d.UsedGiB, true
		}
	}
	return 0, false
}

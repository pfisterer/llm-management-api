package usage

import (
	"strings"
	"time"
)

// ProjectStorage is the person a project's storage is booked to: it belongs to the project, not to one member.
const ProjectStorage = "Projektspeicher"

// HomeRows turns the used space of the projects' directories on the fileserver (ws-<slug> → GiB, workspace SetFileserverUsage) into rows with profile "home", each booked to its project as ProjectStorage. Anything else (a folder inside a directory, another name) is left out.
func HomeRows(used map[string]float64, now time.Time) []Row {
	day := Day(now)
	var rows []Row
	for dir, gib := range used {
		slug, ok := strings.CutPrefix(dir, "ws-")
		if !ok || slug == "" || strings.Contains(slug, "/") {
			continue
		}
		rows = append(rows, Row{Day: day, Project: slug, Person: ProjectStorage, Profile: "home", HomeGB: gib, UpdatedAt: now})
	}
	return rows
}

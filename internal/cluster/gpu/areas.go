package gpu

// The areas below ~/dhbw (workspace.Area) in the pods this service builds: batch jobs and the files pods, each through its session on the fileserver (fileserver.go). The hub mounts the same for the servers (jupyterhub-values.yaml.j2), the GPU kernel pods take the server's mounts.

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
)

// areaDirsScript runs in the init container dhbw-dirs (fsDirsInit) with the home at /ws/$1, as the person: it makes the home, each area's mount point in it and the folder below /ws the remaining arguments name (home-relative mount and dir in turns; on the fileserver the dir is the home itself, which exists), so that none appears as root's (Kubernetes would create a missing mount point as root), and writes the README of ~/dhbw. The empty mount point ~/project-shared of the shared folder's former place goes.
const areaDirsScript = `set -e
h="/ws/$1"; shift
mkdir -p "$h"
while [ $# -ge 2 ]; do mkdir -p "$h/$1" "/ws/$2"; shift 2; done
[ ! -d "$h/dhbw" ] || [ -f "$h/dhbw/README.txt" ] || printf '%s\n' "$DHBW_AREAS_README" > "$h/dhbw/README.txt" || true
rmdir "$h/project-shared" 2>/dev/null || true
`

// AreasReadme is what ~/dhbw/README.txt says.
const AreasReadme = `Hier haengt die DHBW Cloud gemeinsame Ordner ein:
  project/          der gemeinsame Ordner des Projekts
  groups/<gruppe>/  die Ordner der eigenen Gruppen
Was hier liegt, sehen auch andere. Eigene Dateien gehoeren direkt ins Home.

The DHBW Cloud mounts shared folders here:
  project/          the project's shared folder
  groups/<group>/   the folders of your groups
Others see what is here. Keep your own files in your home.`

// areasKey tells area sets apart in the key of a files pod: a person whose groups changed gets a new pod rather than the old mounts.
func areasKey(areas []workspace.Area) string {
	h := sha256.New()
	for _, a := range areas {
		ro := "w"
		if a.ReadOnly {
			ro = "r"
		}
		h.Write([]byte(a.Mount + "\x00" + a.Dir + "\x00" + ro + "\x00"))
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// areaOf is the area rel lies in or is (false: none); rel is home-relative and cleaned.
func areaOf(rel string, areas []workspace.Area) (workspace.Area, bool) {
	for _, a := range areas {
		if rel == a.Mount || strings.HasPrefix(rel, a.Mount+"/") {
			return a, true
		}
	}
	return workspace.Area{}, false
}

// areaNames lists the writable areas for a message ("keine" when there are none).
func areaNames(areas []workspace.Area) string {
	names := []string{}
	for _, a := range areas {
		if !a.ReadOnly {
			names = append(names, "~/"+a.Mount)
		}
	}
	if len(names) == 0 {
		return "–"
	}
	return strings.Join(names, ", ")
}

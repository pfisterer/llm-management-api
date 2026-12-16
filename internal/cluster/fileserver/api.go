// Package fileserver is the contract between llm-management-api and the fileserver agent on the Samba VM (aiaas-deployment, docs/plan-fileserver-smb.md): the desired state the service pushes, the names both sides derive from it, and the service's client. The agent itself is in ./agent, its program in cmd/fileserver-agent.
//
// Layout on the fileserver's data volume (/srv/data), the same as it was on JuiceFS (projects moved there with rsync):
//
//	ws-<slug>/homes/<person>    home of a person in the project
//	ws-<slug>/project-shared    the project's shared folder
//	ws-<slug>/groups/<id>       folder of a work group
//
// Every such directory is one XFS project (quota and usage) and one Samba share. Who may use a share is decided by two Unix groups per directory, one for writing and one for reading; a session user is a member of the groups of the areas its session mounts. Shares change with projects, sessions only touch the user database.
//
// The project's own limit: XFS project quotas cannot nest (a file has one project id), so the whole project is bounded by a group quota instead. Every project has a Unix group (ProjectGroupName), every share of the project writes with it (Samba force group, so every file of the project belongs to it and clients cannot change that), and the group's XFS quota is the project's size. The volume is mounted with prjquota and grpquota.
package fileserver

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"time"
)

// State is everything the agent keeps: the projects' directories with their limits and the sessions that are allowed in. Pushed whole (PUT /v1/state) every minute; the agent creates what is missing and removes sessions and shares that are not in it. Data is never removed by a push, only by Remove.
type State struct {
	Projects []Project `json:"projects"`
	Sessions []Session `json:"sessions"`
}

// Project is one workspace project's directories and its limit: LimitGiB bounds all of them together (group quota of its ProjectGroupName); 0 = no limit, usage is still counted.
type Project struct {
	Slug     string `json:"slug"`
	LimitGiB int    `json:"limit_gib,omitempty"`
	Dirs     []Dir  `json:"dirs"`
}

// Dir is a directory with a quota. LimitGiB 0: no limit, usage is still counted.
type Dir struct {
	Path     string `json:"path"`
	LimitGiB int    `json:"limit_gib"`
}

// Session is one Samba user with a random password, allowed into the shares of its areas. One per running server (its GPU kernels share it), one per job, one per job file server pod.
type Session struct {
	User     string `json:"user"`
	Password string `json:"password"`
	Areas    []Area `json:"areas"`
}

// Area is one directory a session mounts, written or only read.
type Area struct {
	Dir      string `json:"dir"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// StateReply is the agent's answer to a push: the used bytes of every directory with an XFS project, and what failed (the rest was applied). Findings are the result of the agent's last nightly scan for directories with many files (ScannedAt is when it ended; nil before the first scan), sent with every push so a restarted service has them at once.
type StateReply struct {
	Usage     map[string]int64 `json:"usage"`
	Errors    []string         `json:"errors,omitempty"`
	Findings  []Finding        `json:"findings,omitempty"`
	ScannedAt *time.Time       `json:"scanned_at,omitempty"`
}

// Finding is a directory with many files below one of the project directories (docs/plan-fileserver-smb.md, "Viele kleine Dateien"): over SMB every file costs a round trip, so environments and datasets of many small files are slow, above all on nodes far from the fileserver. Files and Read count the files of its subtree that no deeper finding holds; Read are those read after they were created and within the scan's read window (atime after birth, so copying or creating a file does not count as reading it). Read decides whether anybody suffers from it: files that only lie there cost nothing.
type Finding struct {
	Dir      string     `json:"dir"`  // the project directory it lies in, e.g. ws-<slug>/homes/<person>
	Path     string     `json:"path"` // relative to Dir, never empty
	Kind     string     `json:"kind"` // what it is, Kind* (by its marker files), KindFiles when nothing matched
	Files    int        `json:"files"`
	Read     int        `json:"read"`
	LastRead *time.Time `json:"last_read,omitempty"`
}

// Kinds of a Finding: what its marker files say it is. The texts of the notification differ by kind; whether one is sent does not.
const (
	KindPython = "python" // venv (pyvenv.cfg), site-packages, ~/.local/lib
	KindConda  = "conda"  // conda environment (conda-meta)
	KindNode   = "node"   // node_modules
	KindJava   = "java"   // ~/.m2, ~/.gradle
	KindRust   = "rust"   // ~/.cargo, target/ next to a Cargo.toml
	KindJulia  = "julia"  // ~/.julia
	KindR      = "r"      // ~/R (R_LIBS_USER)
	KindCache  = "cache"  // .cache
	KindGit    = "git"    // .git with many loose objects
	KindFiles  = "files"  // anything else: a dataset or other collection of many small files
)

// RemoveRequest deletes a directory and everything in it: a whole project (ws-<slug>) or one of its directories.
type RemoveRequest struct {
	Path string `json:"path"`
}

var (
	projectRe = regexp.MustCompile(`^ws-[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	dirRe     = regexp.MustCompile(`^ws-[a-z0-9]([a-z0-9-]*[a-z0-9])?/(homes/[a-z0-9]([a-z0-9-]*[a-z0-9])?|project-shared|groups/[0-9a-f]{8})$`)
	userRe    = regexp.MustCompile(`^s-[0-9a-f]{16}$`)
	// ShareRe matches every share and (without the last letter) every Unix group the agent manages, and nothing else.
	ShareRe = regexp.MustCompile(`^a[0-9a-f]{14}$`)
	GroupRe = regexp.MustCompile(`^a[0-9a-f]{14}[rw]$`)
	// ProjectGroupRe matches every project group (ProjectGroupName).
	ProjectGroupRe = regexp.MustCompile(`^p[0-9a-f]{14}$`)
)

// ProjectDir is the project's directory on the volume.
func ProjectDir(slug string) string { return "ws-" + slug }

// HomeDir, SharedDir and GroupDir are the directories of a project's areas.
func HomeDir(slug, person string) string { return ProjectDir(slug) + "/homes/" + person }
func SharedDir(slug string) string       { return ProjectDir(slug) + "/project-shared" }
func GroupDir(slug, id string) string    { return ProjectDir(slug) + "/groups/" + id }

// ValidDir reports whether p is a directory the agent may create, limit and share.
func ValidDir(p string) bool { return dirRe.MatchString(p) }

// ValidProject reports whether p is a project directory (ws-<slug>).
func ValidProject(p string) bool { return projectRe.MatchString(p) }

// ValidUser reports whether u is a session user name.
func ValidUser(u string) bool { return userRe.MatchString(u) }

// ShareName is the Samba share of a directory: a hash, because slugs and person names are longer than Unix group names may be (32) and the share and its groups are named alike. The client mounts //<server>/<ShareName(dir)>.
func ShareName(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return "a" + hex.EncodeToString(sum[:])[:14]
}

// GroupName is the Unix group whose members may write (readOnly false) or only read the directory's share.
func GroupName(dir string, readOnly bool) string {
	if readOnly {
		return ShareName(dir) + "r"
	}
	return ShareName(dir) + "w"
}

// ProjectGroupName is the Unix group every file of the project belongs to: its shares write with it, its XFS group quota is the project's limit.
func ProjectGroupName(slug string) string {
	sum := sha256.Sum256([]byte(ProjectDir(slug)))
	return "p" + hex.EncodeToString(sum[:])[:14]
}

// Validate checks a state before the agent touches anything.
func (s State) Validate() error {
	seen := map[string]bool{}
	for _, p := range s.Projects {
		if !projectRe.MatchString(ProjectDir(p.Slug)) {
			return fmt.Errorf("project %q: invalid slug", p.Slug)
		}
		if p.LimitGiB < 0 {
			return fmt.Errorf("project %q: negative limit", p.Slug)
		}
		for _, d := range p.Dirs {
			if !dirRe.MatchString(d.Path) || d.Path[:len(ProjectDir(p.Slug))+1] != ProjectDir(p.Slug)+"/" {
				return fmt.Errorf("project %q: invalid directory %q", p.Slug, d.Path)
			}
			if d.LimitGiB < 0 {
				return fmt.Errorf("directory %q: negative limit", d.Path)
			}
			if seen[d.Path] {
				return fmt.Errorf("directory %q twice", d.Path)
			}
			seen[d.Path] = true
		}
	}
	users := map[string]bool{}
	for _, se := range s.Sessions {
		if err := se.Validate(); err != nil {
			return err
		}
		if users[se.User] {
			return fmt.Errorf("session %q twice", se.User)
		}
		users[se.User] = true
	}
	return nil
}

// Validate checks one session.
func (s Session) Validate() error {
	if !userRe.MatchString(s.User) {
		return fmt.Errorf("session %q: invalid user name", s.User)
	}
	if len(s.Password) < 16 || len(s.Password) > 128 {
		return fmt.Errorf("session %q: password must have 16 to 128 characters", s.User)
	}
	for _, c := range s.Password {
		if c < 0x21 || c > 0x7e {
			return fmt.Errorf("session %q: password must be printable ASCII without spaces", s.User)
		}
	}
	for _, a := range s.Areas {
		if !dirRe.MatchString(a.Dir) {
			return fmt.Errorf("session %q: invalid area %q", s.User, a.Dir)
		}
	}
	return nil
}

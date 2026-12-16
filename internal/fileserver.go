package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/pfisterer/llm-management-api/internal/access"
	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver"
	"github.com/pfisterer/llm-management-api/internal/cluster/gpu"
	"github.com/pfisterer/llm-management-api/internal/cluster/manyfiles"
	"github.com/pfisterer/llm-management-api/internal/cluster/research"
	"github.com/pfisterer/llm-management-api/internal/cluster/usage"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
)

// notifySource names this service in the events it sends to the notification service.
const notifySource = "llm-management-api"

// fileserverBookEvery is how often the fileserver's sizes are booked and its group folders and gone projects are removed; the state push runs every minute.
const fileserverBookEvery = 15 * time.Minute

// setupFileserver turns the sessions on: the agent's client and the sealing key, derived from the credentials key so the two never share one.
func setupFileserver(cfg Config, credentialsKey []byte, gpuSvc *gpu.Service, st gpu.FSSessionStore) error {
	if cfg.FileserverAddress == "" {
		return errors.New("FILESERVER_ADDRESS missing")
	}
	client, err := fileserver.NewClient(strings.TrimRight(cfg.FileserverURL, "/"), cfg.FileserverToken, cfg.FileserverCA, 30*time.Second)
	if err != nil {
		return err
	}
	return gpuSvc.SetFileserver(gpu.FileserverConfig{Address: cfg.FileserverAddress, Key: fileserverKey(credentialsKey)}, client, st)
}

// fileserverKey is the key that seals the sessions' passwords, derived from the credentials key.
func fileserverKey(credentialsKey []byte) []byte {
	mac := hmac.New(sha256.New, credentialsKey)
	mac.Write([]byte("fileserver-sessions"))
	return mac.Sum(nil)
}

// fileserverLoop is the minute of the fileserver: the sessions whose owner is gone end, the agent gets the whole state (directories with their limits, sessions), and every fileserverBookEvery its answer is booked: the projects' sizes in the usage books and the storage view, the group folders of removed groups and the data of projects gone for StorageGrace are removed.
type fileserverLoop struct {
	gpu      *gpu.Service
	ws       *workspace.Service
	access   *access.Service
	usage    usage.Store
	remove   bool // WORKSPACE_GROUP_DIRS_REMOVE
	log      *zap.SugaredLogger
	lastBook time.Time
	people   map[string][]string // who used each project in the last year, as of lastBook
	// manyFiles tells people about directories with many files that are in use, from the agent's nightly scan; nil = off.
	manyFiles *manyfiles.Service
}

func (l *fileserverLoop) run(ctx context.Context) {
	l.gpu.SweepFSSessions(ctx)
	now := time.Now()
	book := now.Sub(l.lastBook) >= fileserverBookEvery
	if book || l.people == nil {
		people, err := l.usedBy(ctx, now)
		if err != nil {
			l.log.Warnw("fileserver: usage not readable, homes as before", "error", err)
		} else {
			l.people = people
		}
	}
	homes := map[string]string{} // home directory → person, for the many-files rule
	projects, err := l.ws.FileserverProjects(ctx, l.people, func(ctx context.Context, email string) workspace.Home {
		dir := gpu.HubUserSlug(email)
		homes[dir] = email
		return workspace.Home{Dir: dir, Tokens: l.access.Who(ctx, email).Tokens}
	})
	if err != nil {
		l.log.Warnw("fileserver: projects not readable, no push", "error", err)
		return
	}
	sessions, err := l.gpu.FSSessionsState(ctx)
	if err != nil {
		l.log.Warnw("fileserver: sessions not readable, no push", "error", err)
		return
	}
	reply, err := l.gpu.FileserverAgent().ApplyState(ctx, fileserver.State{Projects: projects, Sessions: sessions})
	if err != nil {
		l.log.Warnw("fileserver: state not applied", "error", err)
		return
	}
	for _, e := range reply.Errors {
		l.log.Warnw("fileserver: step failed", "error", e)
	}
	if l.manyFiles != nil && reply.ScannedAt != nil {
		l.manyFiles.Handle(ctx, reply.Findings, *reply.ScannedAt, func(home string) (string, bool) {
			p, ok := homes[home]
			return p, ok
		})
	}
	if !book {
		return
	}
	l.lastBook = now
	l.bookUsage(ctx, reply.Usage, now)
}

// usedBy are the people with usage in each project in the last year, whose homes stay (FileserverProjects).
func (l *fileserverLoop) usedBy(ctx context.Context, now time.Time) (map[string][]string, error) {
	rows, err := l.usage.Range(ctx, now.AddDate(-1, 0, 0), now)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, r := range rows {
		if strings.Contains(r.Person, "@") {
			out[r.Project] = append(out[r.Project], r.Person)
		}
	}
	return out, nil
}

func (l *fileserverLoop) bookUsage(ctx context.Context, used map[string]int64, now time.Time) {
	totals, plan, err := l.ws.SetFileserverUsage(ctx, used, l.remove)
	if err != nil {
		l.log.Warnw("fileserver: usage not booked", "error", err)
		return
	}
	if err := l.usage.Add(ctx, usage.HomeRows(totals, now)); err != nil {
		l.log.Warnw("fileserver: sizes not booked", "error", err)
	}
	agent := l.gpu.FileserverAgent()
	for _, step := range plan {
		l.log.Infow("fileserver group folder", "step", step)
		if path, ok := strings.CutPrefix(step, "remove "); ok {
			if err := agent.Remove(ctx, path); err != nil {
				l.log.Warnw("fileserver: group folder not removed", "path", path, "error", err)
			}
		}
	}
	gone, err := l.ws.FileserverOrphans(ctx, used)
	if err != nil {
		l.log.Warnw("fileserver: projects not readable, nothing removed", "error", err)
		return
	}
	if len(gone) == 0 {
		return
	}
	pods, err := l.gpu.WorkspacePods(ctx)
	if err != nil {
		l.log.Warnw("fileserver: workspaces not listable, nothing removed", "error", err)
		return
	}
	for _, dir := range gone {
		project := strings.TrimPrefix(dir, workspace.StoragePVCPrefix)
		for _, p := range pods {
			if p.Project == project && workspace.IsServerProfile(p.Profile) {
				if err := l.gpu.EndServer(ctx, p.Person, p.Server, research.EndProjectDeleted); err != nil {
					l.log.Warnw("fileserver: ending a server of a deleted project failed", "project", project, "server", p.Server, "error", err)
				}
			}
		}
		if err := l.gpu.EndFSSessionsOf(ctx, project); err != nil {
			l.log.Warnw("fileserver: sessions of a deleted project not ended", "project", project, "error", err)
			continue
		}
		if err := agent.Remove(ctx, dir); err != nil {
			l.log.Warnw("fileserver: data of a deleted project not removed", "dir", dir, "error", err)
			continue
		}
		l.log.Infow("fileserver: data of a deleted project removed", "dir", dir, "project", project)
	}
}

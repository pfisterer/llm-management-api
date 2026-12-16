package gpu

// Sessions on the fileserver (aiaas-deployment docs/plan-fileserver-smb.md, fileserver package): for every project (all of them are on the fileserver, workspace.BackendSMB) every server, batch job and files pod gets a Samba user of its own with a random password, allowed into exactly the areas the person may see, and mounts them through static PVs of csi-driver-smb with nodeStageSecretRef: the kubelet hands the session's Secret to the driver on the pod's node only. Ending the session deletes the user on the fileserver, which closes its connections at once, then the Kubernetes objects.
//
// Objects of a session <id> in the workspace namespace: Secret fs-sess-<id> (username, password), and per area n a PVC fs-sess-<id>-<n> bound to the PV of the same name; all labelled dhbw.cloud/fs-session=<id>. The password is kept sealed in the database too: the agent's state push carries every live session, so a fileserver rebuilt after a takeover lets them in again.

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
)

// Kinds of sessions and what owns them: a server's pod (its name), a batch job (its id), a files pod (its name).
const (
	FSServer = "server"
	FSJob    = "job"
	FSFiles  = "files"
)

const (
	fsLabel        = "dhbw.cloud/fs-session"
	fsPrefix       = "fs-sess-"
	smbDriver      = "smb.csi.k8s.io"
	fsServerGrace  = 15 * time.Minute // a server's pod may take this long to appear (image pull, queue)
	fsFilesGrace   = 2 * time.Minute
	fsOrphanMinAge = 2 * time.Minute // objects without a session are left this long: their session may be being written
)

// DefaultSMBMountOptions are the mount options of every session's volumes: SMB 3.1.1 with the POSIX extensions, symlinks as mfsymlinks files (Samba has no other way to keep them), no byte-range locks across nodes (SQLite fails otherwise), every file uid 1000 / gid 100 as in the pods, soft so a pod gets an error instead of hanging when the fileserver is gone. closetimeo=0: no deferred close; with it (default 1 s) `rm -rf` of every git repository failed on .git/objects with "Permission denied" (the read-only objects are deleted through a handle the client keeps open, so the folder is not empty yet; staging 10.12.2026), at the price of about 1.5 times as long for many small files.
var DefaultSMBMountOptions = []string{"vers=3.1.1", "posix", "mfsymlinks", "nobrl", "uid=1000", "forceuid", "gid=100", "forcegid", "soft", "cache=strict", "closetimeo=0"}

// jupyterRuntimeDir is where Jupyter's runtime files go in jobs and GPU kernels (connection files, papermill's kernel): the pod's own disk, not the home. On the fileserver a file just created or opened briefly shows the mount's file_mode 0755 instead of its 0600 (cifs client of kernel 7.0 with POSIX extensions), and Jupyter refuses such files. The hub sets the same for the servers (singleuser.extraEnv).
const jupyterRuntimeDir = "/tmp/jupyter-runtime"

// FileserverConfig: where the nodes mount from and how.
type FileserverConfig struct {
	Address      string   // the fileserver's address on the nodes' network
	MountOptions []string // empty = DefaultSMBMountOptions
	Key          []byte   // 32 bytes, seals the sessions' passwords in the database
}

// FSAgent is the fileserver agent (fileserver.Client).
type FSAgent interface {
	ApplyState(ctx context.Context, s fileserver.State) (fileserver.StateReply, error)
	AddSession(ctx context.Context, s fileserver.Session) error
	DeleteSession(ctx context.Context, user string) error
	Remove(ctx context.Context, path string) error
}

// FSArea is one directory of a session and where its pods mount it: Mount relative to the home, empty for the home itself.
type FSArea struct {
	Dir      string `json:"dir"`
	Mount    string `json:"mount"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// FSSession is a session as the database keeps it.
type FSSession struct {
	ID        string `gorm:"primaryKey"`
	Kind      string `gorm:"uniqueIndex:fs_session_owner;not null"`
	Owner     string `gorm:"uniqueIndex:fs_session_owner;not null"`
	Project   string `gorm:"index"`
	Person    string
	Sealed    []byte
	Areas     []FSArea `gorm:"serializer:json"`
	CreatedAt time.Time
}

func (FSSession) TableName() string { return "workspace_fs_sessions" }

// User is the session's Samba user.
func (r FSSession) User() string { return "s-" + r.ID }

// FSClaim is one volume of a session as a pod mounts it: the PVC, where below the home (empty = the home) and whether read-only.
type FSClaim struct {
	Claim    string `json:"claim"`
	Mount    string `json:"mount"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// Claims are the session's volumes in the order of its areas (home first).
func (r FSSession) Claims() []FSClaim {
	out := make([]FSClaim, 0, len(r.Areas))
	for i, a := range r.Areas {
		out = append(out, FSClaim{Claim: fsObjectName(r.ID, i), Mount: a.Mount, ReadOnly: a.ReadOnly})
	}
	return out
}

func fsObjectName(id string, n int) string { return fmt.Sprintf("%s%s-%d", fsPrefix, id, n) }

// FSSessionStore keeps the sessions.
type FSSessionStore interface {
	FSSessions(ctx context.Context) ([]FSSession, error)
	FSSession(ctx context.Context, kind, owner string) (FSSession, error) // ErrNotFound when there is none
	SaveFSSession(ctx context.Context, r FSSession) error
	DeleteFSSession(ctx context.Context, id string) error
	SetFSSessionSealed(ctx context.Context, id string, sealed []byte) error // the password sealed again (change of the key)
}

// MemoryFSSessionStore is an FSSessionStore in memory.
type MemoryFSSessionStore struct {
	mu   sync.Mutex
	rows map[string]FSSession
}

func NewMemoryFSSessionStore() *MemoryFSSessionStore {
	return &MemoryFSSessionStore{rows: map[string]FSSession{}}
}

func (m *MemoryFSSessionStore) FSSessions(context.Context) ([]FSSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]FSSession, 0, len(m.rows))
	for _, r := range m.rows {
		out = append(out, r)
	}
	return out, nil
}

func (m *MemoryFSSessionStore) FSSession(_ context.Context, kind, owner string) (FSSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.Kind == kind && r.Owner == owner {
			return r, nil
		}
	}
	return FSSession{}, ErrNotFound
}

func (m *MemoryFSSessionStore) SaveFSSession(_ context.Context, r FSSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, o := range m.rows {
		if id != r.ID && o.Kind == r.Kind && o.Owner == r.Owner {
			return fmt.Errorf("session of %s %s exists", r.Kind, r.Owner)
		}
	}
	m.rows[r.ID] = r
	return nil
}

func (m *MemoryFSSessionStore) SetFSSessionSealed(_ context.Context, id string, sealed []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	if !ok {
		return ErrNotFound
	}
	r.Sealed = sealed
	m.rows[id] = r
	return nil
}

func (m *MemoryFSSessionStore) DeleteFSSession(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, id)
	return nil
}

// GormFSSessionStore is an FSSessionStore in the database.
type GormFSSessionStore struct{ db *gorm.DB }

func NewGormFSSessionStore(db *gorm.DB) (*GormFSSessionStore, error) {
	if err := db.AutoMigrate(&FSSession{}); err != nil {
		return nil, err
	}
	return &GormFSSessionStore{db: db}, nil
}

func (g *GormFSSessionStore) FSSessions(ctx context.Context) ([]FSSession, error) {
	var out []FSSession
	return out, g.db.WithContext(ctx).Find(&out).Error
}

func (g *GormFSSessionStore) FSSession(ctx context.Context, kind, owner string) (FSSession, error) {
	var r FSSession
	err := g.db.WithContext(ctx).First(&r, "kind = ? AND owner = ?", kind, owner).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return r, ErrNotFound
	}
	return r, err
}

func (g *GormFSSessionStore) SaveFSSession(ctx context.Context, r FSSession) error {
	return g.db.WithContext(ctx).Create(&r).Error
}

func (g *GormFSSessionStore) SetFSSessionSealed(ctx context.Context, id string, sealed []byte) error {
	return g.db.WithContext(ctx).Model(&FSSession{}).Where("id = ?", id).Update("sealed", sealed).Error
}

func (g *GormFSSessionStore) DeleteFSSession(ctx context.Context, id string) error {
	return g.db.WithContext(ctx).Delete(&FSSession{}, "id = ?", id).Error
}

// fsState is the service's fileserver part; nil = no fileserver.
type fsState struct {
	cfg   FileserverConfig
	agent FSAgent
	store FSSessionStore
	aead  cipher.AEAD
	// mu serialises start and end per owner within this process (a hub retrying a start).
	mu sync.Mutex
}

// SetFileserver turns sessions on the fileserver on.
func (s *Service) SetFileserver(cfg FileserverConfig, agent FSAgent, st FSSessionStore) error {
	if cfg.Address == "" || agent == nil || st == nil {
		return errors.New("fileserver: address, agent and store required")
	}
	if len(cfg.MountOptions) == 0 {
		cfg.MountOptions = DefaultSMBMountOptions
	}
	block, err := aes.NewCipher(cfg.Key)
	if err != nil {
		return fmt.Errorf("fileserver key: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	s.fs = &fsState{cfg: cfg, agent: agent, store: st, aead: aead}
	return nil
}

// Fileserver tells whether sessions on the fileserver are on.
func (s *Service) Fileserver() bool { return s.fs != nil }

// FileserverAgent is the agent, for the state push (nil without fileserver).
func (s *Service) FileserverAgent() FSAgent {
	if s.fs == nil {
		return nil
	}
	return s.fs.agent
}

func (f *fsState) seal(id, password string) []byte {
	nonce := make([]byte, f.aead.NonceSize())
	_, _ = rand.Read(nonce)
	return f.aead.Seal(nonce, nonce, []byte(password), []byte(id))
}

func (f *fsState) open(r FSSession) (string, error) {
	n := f.aead.NonceSize()
	if len(r.Sealed) < n {
		return "", errors.New("sealed password too short")
	}
	pw, err := f.aead.Open(nil, r.Sealed[:n], r.Sealed[n:], []byte(r.ID))
	return string(pw), err
}

// ResealFSSessions is the change of the key (WORKSPACE_CREDENTIALS_KEY_PREVIOUS, the sessions' key derived from it): every session password that the current key does not open but the previous one does is sealed again with the current key; a second run changes nothing. Returns how many were sealed again and how many neither key opens (those stay out of the state push as before).
func (s *Service) ResealFSSessions(ctx context.Context, previous []byte) (resealed, unreadable int, err error) {
	if s.fs == nil {
		return 0, 0, nil
	}
	block, err := aes.NewCipher(previous)
	if err != nil {
		return 0, 0, fmt.Errorf("previous fileserver key: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return 0, 0, err
	}
	old := &fsState{aead: aead}
	rows, err := s.fs.store.FSSessions(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, r := range rows {
		if _, err := s.fs.open(r); err == nil {
			continue
		}
		pw, err := old.open(r)
		if err != nil {
			unreadable++
			continue
		}
		if err := s.fs.store.SetFSSessionSealed(ctx, r.ID, s.fs.seal(r.ID, pw)); err != nil {
			return resealed, unreadable, err
		}
		resealed++
	}
	return resealed, unreadable, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// FSAreas are the directories of a session for a person in a project: the home (homes/<person's hub slug>, read-only with homeRO) and the areas (workspace.Area, their Dir relative to the project's directory).
func FSAreas(project, person string, areas []workspace.Area, homeRO bool) []FSArea {
	out := []FSArea{{Dir: fileserver.HomeDir(project, HubUserSlug(person)), ReadOnly: homeRO}}
	for _, a := range areas {
		out = append(out, FSArea{Dir: fileserver.ProjectDir(project) + "/" + a.Dir, Mount: a.Mount, ReadOnly: a.ReadOnly})
	}
	return out
}

// StartFSSession makes the session of an owner (a server's pod, a job, a files pod) and its volumes, and returns them for the pod. A session the owner already has is ended first: a server started again under the same name gets new credentials and the areas it may see now.
func (s *Service) StartFSSession(ctx context.Context, kind, owner, project, person string, areas []FSArea) ([]FSClaim, error) {
	f := s.fs
	if f == nil {
		return nil, errors.New("no fileserver")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if old, err := f.store.FSSession(ctx, kind, owner); err == nil {
		if err := s.endFSSession(ctx, old); err != nil {
			return nil, fmt.Errorf("ending the previous session: %w", err)
		}
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	r := FSSession{ID: randomHex(8), Kind: kind, Owner: owner, Project: project, Person: person, Areas: areas, CreatedAt: time.Now().UTC()}
	password := randomHex(24)
	r.Sealed = f.seal(r.ID, password)
	session := fileserver.Session{User: r.User(), Password: password}
	for _, a := range areas {
		session.Areas = append(session.Areas, fileserver.Area{Dir: a.Dir, ReadOnly: a.ReadOnly})
	}
	if err := session.Validate(); err != nil {
		return nil, err
	}
	if err := f.store.SaveFSSession(ctx, r); err != nil {
		return nil, err
	}
	fail := func(err error) ([]FSClaim, error) {
		if e := s.endFSSession(context.WithoutCancel(ctx), r); e != nil {
			s.log.Warnw("session not cleaned up after a failed start", "session", r.ID, "error", e)
		}
		return nil, err
	}
	if err := f.agent.AddSession(ctx, session); err != nil {
		return fail(err)
	}
	if err := s.fsObjects(ctx, r, password); err != nil {
		return fail(err)
	}
	s.log.Infow("fileserver session started", "session", r.ID, "kind", kind, "owner", owner, "project", project, "person", person, "areas", len(areas))
	return r.Claims(), nil
}

// fsObjects creates the session's PVs and PVCs, then its Secret, owned by the first PVC: Kubernetes deletes it with that one, so the service, which may not read or list secrets, never has to find a left-over one. A pod waits for the Secret on its node like for any volume that is not ready yet.
func (s *Service) fsObjects(ctx context.Context, r FSSession, password string) error {
	ns := s.workspaceNamespace()
	labels := map[string]any{fsLabel: r.ID, "dhbw.cloud/project": r.Project}
	secret := fsPrefix + r.ID
	var owner struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
	}
	opts := make([]any, 0, len(s.fs.cfg.MountOptions))
	for _, o := range s.fs.cfg.MountOptions {
		opts = append(opts, o)
	}
	for i, a := range r.Areas {
		name := fsObjectName(r.ID, i)
		pv := map[string]any{
			"apiVersion": "v1", "kind": "PersistentVolume",
			"metadata": map[string]any{"name": name, "labels": labels},
			"spec": map[string]any{
				"capacity":                      map[string]any{"storage": "1Gi"},
				"accessModes":                   []any{"ReadWriteMany"},
				"persistentVolumeReclaimPolicy": "Retain",
				"storageClassName":              "",
				"mountOptions":                  opts,
				"claimRef":                      map[string]any{"namespace": ns, "name": name},
				"csi": map[string]any{
					"driver":             smbDriver,
					"volumeHandle":       name,
					"readOnly":           false,
					"volumeAttributes":   map[string]any{"source": "//" + s.fs.cfg.Address + "/" + fileserver.ShareName(a.Dir)},
					"nodeStageSecretRef": map[string]any{"name": secret, "namespace": ns},
				},
			},
		}
		if err := s.k8s.do(ctx, http.MethodPost, "/api/v1/persistentvolumes", pv, nil); err != nil {
			return fmt.Errorf("volume %s: %w", name, err)
		}
		pvc := map[string]any{
			"apiVersion": "v1", "kind": "PersistentVolumeClaim",
			"metadata": map[string]any{"name": name, "labels": labels},
			"spec": map[string]any{
				"accessModes":      []any{"ReadWriteMany"},
				"storageClassName": "",
				"volumeName":       name,
				"resources":        map[string]any{"requests": map[string]any{"storage": "1Gi"}},
			},
		}
		var out any
		if i == 0 {
			out = &owner
		}
		if err := s.k8s.do(ctx, http.MethodPost, "/api/v1/namespaces/"+ns+"/persistentvolumeclaims", pvc, out); err != nil {
			return fmt.Errorf("claim %s: %w", name, err)
		}
	}
	err := s.k8s.do(ctx, http.MethodPost, "/api/v1/namespaces/"+ns+"/secrets", map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": secret, "labels": labels, "ownerReferences": []any{map[string]any{
			"apiVersion": "v1", "kind": "PersistentVolumeClaim", "name": fsObjectName(r.ID, 0), "uid": owner.Metadata.UID,
		}}},
		"type":       "Opaque",
		"stringData": map[string]any{"username": r.User(), "password": password},
	}, nil)
	if err != nil {
		return fmt.Errorf("secret: %w", err)
	}
	return nil
}

// EndFSSession ends the owner's session; none is no error.
func (s *Service) EndFSSession(ctx context.Context, kind, owner string) error {
	f := s.fs
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.store.FSSession(ctx, kind, owner)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.endFSSession(ctx, r)
}

// endFSSession: the user on the fileserver first (access ends at once), then the objects, then the row; a failing step leaves the row, and the next sweep tries again.
func (s *Service) endFSSession(ctx context.Context, r FSSession) error {
	if err := s.fs.agent.DeleteSession(ctx, r.User()); err != nil {
		return err
	}
	if err := s.deleteFSObjects(ctx, r.ID, len(r.Areas)); err != nil {
		return err
	}
	if err := s.fs.store.DeleteFSSession(ctx, r.ID); err != nil {
		return err
	}
	s.log.Infow("fileserver session ended", "session", r.ID, "kind", r.Kind, "owner", r.Owner)
	return nil
}

func (s *Service) deleteFSObjects(ctx context.Context, id string, areas int) error {
	ns := s.workspaceNamespace()
	del := func(path string) error {
		err := s.k8s.do(ctx, http.MethodDelete, path, nil, nil)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	var errs []error
	for i := range areas {
		name := fsObjectName(id, i)
		errs = append(errs, del("/api/v1/namespaces/"+ns+"/persistentvolumeclaims/"+name), del("/api/v1/persistentvolumes/"+name))
	}
	errs = append(errs, del("/api/v1/namespaces/"+ns+"/secrets/"+fsPrefix+id))
	return errors.Join(errs...)
}

// FSSessionsState are the live sessions with their passwords, for the agent's state push.
func (s *Service) FSSessionsState(ctx context.Context) ([]fileserver.Session, error) {
	if s.fs == nil {
		return nil, nil
	}
	rows, err := s.fs.store.FSSessions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]fileserver.Session, 0, len(rows))
	for _, r := range rows {
		pw, err := s.fs.open(r)
		if err != nil {
			s.log.Warnw("session password not readable, session left out", "session", r.ID, "error", err)
			continue
		}
		se := fileserver.Session{User: r.User(), Password: pw}
		for _, a := range r.Areas {
			se.Areas = append(se.Areas, fileserver.Area{Dir: a.Dir, ReadOnly: a.ReadOnly})
		}
		out = append(out, se)
	}
	return out, nil
}

// SweepFSSessions ends the sessions whose owner is gone (a server's or files pod's pod after its grace, a job that is no longer queued or running) and deletes objects of sessions that no longer exist; every minute with the state push.
func (s *Service) SweepFSSessions(ctx context.Context) { s.sweepFSSessions(ctx, time.Now()) }

func (s *Service) sweepFSSessions(ctx context.Context, now time.Time) {
	f := s.fs
	if f == nil {
		return
	}
	rows, err := f.store.FSSessions(ctx)
	if err != nil {
		s.log.Warnw("fileserver sessions not readable", "error", err)
		return
	}
	ns := s.workspaceNamespace()
	live := map[string]bool{}
	for _, r := range rows {
		live[r.ID] = true
		alive, err := s.fsOwnerAlive(ctx, ns, r, now)
		if err != nil {
			s.log.Warnw("owner of a fileserver session not checkable", "session", r.ID, "kind", r.Kind, "owner", r.Owner, "error", err)
			continue
		}
		if alive {
			continue
		}
		f.mu.Lock()
		err = s.endFSSession(ctx, r)
		f.mu.Unlock()
		if err != nil {
			s.log.Warnw("fileserver session not ended", "session", r.ID, "error", err)
		}
	}
	s.sweepFSObjects(ctx, ns, live, now)
}

func (s *Service) fsOwnerAlive(ctx context.Context, ns string, r FSSession, now time.Time) (bool, error) {
	switch r.Kind {
	case FSJob:
		if s.jobs == nil {
			return false, nil
		}
		j, err := s.jobs.Job(ctx, r.Owner)
		if errors.Is(err, ErrNotFound) {
			return now.Sub(r.CreatedAt) < fsFilesGrace, nil
		}
		if err != nil {
			return false, err
		}
		return j.live(), nil
	default:
		grace := fsServerGrace
		if r.Kind == FSFiles {
			grace = fsFilesGrace
		}
		var pod map[string]any
		err := s.k8s.do(ctx, http.MethodGet, "/api/v1/namespaces/"+ns+"/pods/"+url.PathEscape(r.Owner), nil, &pod)
		if errors.Is(err, ErrNotFound) {
			return now.Sub(r.CreatedAt) < grace, nil
		}
		if err != nil {
			return false, err
		}
		phase := str(obj(pod, "status"), "phase")
		return phase != "Succeeded" && phase != "Failed", nil
	}
}

// sweepFSObjects deletes PVCs and PVs of sessions that are gone (a crash between the steps of a start or an end), once they are older than fsOrphanMinAge; their Secret goes with the first PVC (fsObjects).
func (s *Service) sweepFSObjects(ctx context.Context, ns string, live map[string]bool, now time.Time) {
	sel := "?labelSelector=" + url.QueryEscape(fsLabel)
	for _, path := range []string{"/api/v1/namespaces/" + ns + "/persistentvolumeclaims", "/api/v1/persistentvolumes"} {
		var l map[string]any
		if err := s.k8s.do(ctx, http.MethodGet, path+sel, nil, &l); err != nil {
			s.log.Warnw("fileserver objects not listable", "path", path, "error", err)
			continue
		}
		for _, it := range list(l, "items") {
			m := obj(it.(map[string]any), "metadata")
			id := str(obj(m, "labels"), fsLabel)
			name := str(m, "name")
			created, _ := time.Parse(time.RFC3339, str(m, "creationTimestamp"))
			if id == "" || live[id] || !strings.HasPrefix(name, fsPrefix) || now.Sub(created) < fsOrphanMinAge {
				continue
			}
			if err := s.k8s.do(ctx, http.MethodDelete, path+"/"+name, nil, nil); err != nil && !errors.Is(err, ErrNotFound) {
				s.log.Warnw("fileserver object not deleted", "path", path, "name", name, "error", err)
				continue
			}
			s.log.Infow("fileserver object of an ended session deleted", "path", path, "name", name)
		}
	}
}

// EndFSSessionsOf ends every session in a project, before its data leaves the fileserver.
func (s *Service) EndFSSessionsOf(ctx context.Context, project string) error {
	f := s.fs
	if f == nil {
		return nil
	}
	rows, err := f.store.FSSessions(ctx)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var errs []error
	for _, r := range rows {
		if r.Project == project {
			errs = append(errs, s.endFSSession(ctx, r))
		}
	}
	return errors.Join(errs...)
}

// fsPodVolumes are a pod's volumes and mounts of a session's claims: the home at at, the areas below it; readOnly forces all of them read-only.
func fsPodVolumes(claims []FSClaim, at string, readOnly bool) (volumes, mounts []any) {
	for i, c := range claims {
		name := fmt.Sprintf("fs-%d", i)
		volumes = append(volumes, map[string]any{"name": name, "persistentVolumeClaim": map[string]any{"claimName": c.Claim}})
		m := map[string]any{"name": name, "mountPath": at}
		if c.Mount != "" {
			m["mountPath"] = at + "/" + c.Mount
		}
		if readOnly || c.ReadOnly {
			m["readOnly"] = true
		}
		mounts = append(mounts, m)
	}
	return volumes, mounts
}

// fsDirsInit is the init container dhbw-dirs on the fileserver: the home (the first claim) at /ws/h, where it makes the areas' mount points as the person and the README of ~/dhbw (areaDirsScript, every area's folder being the home itself, which exists).
func fsDirsInit(image string, claims []FSClaim, sec map[string]any) map[string]any {
	cmd := []any{"sh", "-c", areaDirsScript, "dhbw-dirs", "h"}
	for _, c := range claims[1:] {
		cmd = append(cmd, c.Mount, "h")
	}
	return map[string]any{
		"name": "dhbw-dirs", "image": image,
		"command":         cmd,
		"env":             []any{envVar("DHBW_AREAS_README", AreasReadme)},
		"securityContext": sec,
		"resources":       map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "32Mi"}, "limits": map[string]any{"memory": "128Mi"}},
		"volumeMounts":    []any{map[string]any{"name": "fs-0", "mountPath": "/ws/h"}},
	}
}

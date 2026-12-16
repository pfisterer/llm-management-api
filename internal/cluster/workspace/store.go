package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// MemoryStore is for development and tests.
type MemoryStore struct {
	mu   sync.Mutex
	next uint
	m    map[string]Project
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{m: map[string]Project{}} }

func (s *MemoryStore) List(context.Context) ([]Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Project, 0, len(s.m))
	for _, p := range s.m {
		out = append(out, cloneProject(p))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out, nil
}

func (s *MemoryStore) Get(_ context.Context, slug string) (Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.m[slug]
	if !ok {
		return Project{}, ErrNotFound
	}
	return cloneProject(p), nil
}

func (s *MemoryStore) Create(_ context.Context, p *Project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[p.Slug]; ok {
		return ErrExists
	}
	s.next++
	p.ID = s.next
	p.CreatedAt, p.UpdatedAt = time.Now().UTC(), time.Now().UTC()
	s.m[p.Slug] = *p
	return nil
}

func (s *MemoryStore) Update(_ context.Context, p *Project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.m[p.Slug]
	if !ok {
		return ErrNotFound
	}
	s.write(p, cur)
	return nil
}

// write stores p over cur with a new version: microseconds like the database, and always later than cur's, so two writes in the same microsecond are still two versions.
func (s *MemoryStore) write(p *Project, cur Project) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !now.After(cur.UpdatedAt) {
		now = cur.UpdatedAt.Add(time.Microsecond)
	}
	p.ID, p.Slug, p.CreatedAt, p.CreatedBy, p.UpdatedAt = cur.ID, cur.Slug, cur.CreatedAt, cur.CreatedBy, now
	s.m[p.Slug] = *p
}

func (s *MemoryStore) Modify(_ context.Context, slug string, fn func(p *Project) error) (Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.m[slug]
	if !ok {
		return Project{}, ErrNotFound
	}
	p := cloneProject(cur)
	if err := fn(&p); err != nil {
		return Project{}, err
	}
	s.write(&p, cur)
	return p, nil
}

// cloneProject copies the lists a caller changes in place (members, groups and theirs), so neither a refused change nor a caller editing what Get handed out alters the project the memory store holds, as with a database.
func cloneProject(p Project) Project {
	p.Groups = slices.Clone(p.Groups)
	for i := range p.Groups {
		p.Groups[i].Members = slices.Clone(p.Groups[i].Members)
	}
	p.Members = slices.Clone(p.Members)
	return p
}

func (s *MemoryStore) Delete(_ context.Context, slug string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[slug]; !ok {
		return ErrNotFound
	}
	delete(s.m, slug)
	return nil
}

type GormStore struct{ db *gorm.DB }

func NewGormStore(db *gorm.DB) (*GormStore, error) {
	if err := db.AutoMigrate(&Project{}, &storageReport{}); err != nil {
		return nil, err
	}
	if err := migrateProjectGPUs(db); err != nil {
		return nil, err
	}
	if err := migrateSharedWrite(db); err != nil {
		return nil, err
	}
	return &GormStore{db: db}, nil
}

// migrateSharedWrite gives a project from before the setting (16.11.2026; before, the role reader alone decided who only reads the shared folder) its SharedWrite: SharedWriteManagers where it has readers, so they keep only reading, else SharedWriteAll. A no-op once every project has one.
func migrateSharedWrite(db *gorm.DB) error {
	var list []Project
	if err := db.Where("shared_write IS NULL OR shared_write = ''").Find(&list).Error; err != nil {
		return err
	}
	for _, p := range list {
		v := SharedWriteAll
		if slices.ContainsFunc(p.Members, func(m Member) bool { return m.Role == RoleReader }) {
			v = SharedWriteManagers
		}
		if err := db.Model(&Project{}).Where("id = ?", p.ID).Update("shared_write", v).Error; err != nil {
			return err
		}
	}
	return nil
}

// migrateProjectGPUs turns the one number of GPUs a project could use at the same time (Limits.GPUs, which GORM named limit_gp_us) into a number per GPU class: the same number for each class the project allows. A no-op once the column is gone.
func migrateProjectGPUs(db *gorm.DB) error {
	m := db.Migrator()
	if !m.HasColumn(&Project{}, "limit_gp_us") {
		return nil
	}
	type row struct {
		ID         uint
		LimitGPUs  int    `gorm:"column:limit_gp_us"`
		GPUClasses []byte `gorm:"column:gpu_classes"`
	}
	var rows []row
	if err := db.Table("workspace_projects").Select("id, limit_gp_us, gpu_classes").Where("limit_gp_us > 0").Scan(&rows).Error; err != nil {
		return err
	}
	for _, r := range rows {
		var classes []string
		_ = json.Unmarshal(r.GPUClasses, &classes)
		byClass := map[string]int{}
		for _, c := range classes {
			byClass[c] = r.LimitGPUs
		}
		raw, _ := json.Marshal(byClass)
		if err := db.Table("workspace_projects").Where("id = ?", r.ID).Update("gpus_by_class", string(raw)).Error; err != nil {
			return err
		}
	}
	return m.DropColumn(&Project{}, "limit_gp_us")
}

func (s *GormStore) List(ctx context.Context) ([]Project, error) {
	var out []Project
	err := s.db.WithContext(ctx).Order("slug").Find(&out).Error
	return out, err
}

func (s *GormStore) Get(ctx context.Context, slug string) (Project, error) {
	var p Project
	err := s.db.WithContext(ctx).First(&p, "slug = ?", slug).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Project{}, ErrNotFound
	}
	return p, err
}

func (s *GormStore) Create(ctx context.Context, p *Project) error {
	err := s.db.WithContext(ctx).Create(p).Error
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return ErrExists
	}
	return err
}

func (s *GormStore) Update(ctx context.Context, p *Project) error {
	cur, err := s.Get(ctx, p.Slug)
	if err != nil {
		return err
	}
	p.ID, p.CreatedAt, p.CreatedBy = cur.ID, cur.CreatedAt, cur.CreatedBy
	if err := s.db.WithContext(ctx).Save(p).Error; err != nil {
		return err
	}
	// Postgres keeps microseconds (the driver cuts the rest off): the version handed out must be the one read back later.
	p.UpdatedAt = p.UpdatedAt.Truncate(time.Microsecond)
	return nil
}

// Modify reads the project with SELECT … FOR UPDATE inside a transaction, so concurrent changes of the same project (two people joining the last free place of a group, a join and a manager's save) run one after the other; other projects and plain reads are not held up.
func (s *GormStore) Modify(ctx context.Context, slug string, fn func(p *Project) error) (Project, error) {
	var out Project
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var cur Project
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&cur, "slug = ?", slug).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		p := cur
		if err := fn(&p); err != nil {
			return err
		}
		p.ID, p.Slug, p.CreatedAt, p.CreatedBy = cur.ID, cur.Slug, cur.CreatedAt, cur.CreatedBy
		if err := tx.Save(&p).Error; err != nil {
			return err
		}
		p.UpdatedAt = p.UpdatedAt.Truncate(time.Microsecond)
		out = p
		return nil
	})
	return out, err
}

func (s *GormStore) Delete(ctx context.Context, slug string) error {
	res := s.db.WithContext(ctx).Where("slug = ?", slug).Delete(&Project{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// storageReport is the last storage report of one kind ("fsdirs", "groups"; "dirs" and "valkey" of the JuiceFS job are left over and no longer read) as JSON, so a restart of the service does not lose what the fileserver reported.
type storageReport struct {
	Kind string `gorm:"primaryKey"`
	Body string `gorm:"type:text"`
	At   time.Time
}

func (storageReport) TableName() string { return "workspace_storage_reports" }

// ReportStore keeps the last storage reports; the GORM store has it, the memory store does not need it.
type ReportStore interface {
	SaveReport(ctx context.Context, kind, body string, at time.Time) error
	LoadReports(ctx context.Context) (map[string]storageReport, error)
}

func (s *GormStore) SaveReport(ctx context.Context, kind, body string, at time.Time) error {
	return s.db.WithContext(ctx).Save(&storageReport{Kind: kind, Body: body, At: at}).Error
}

func (s *GormStore) LoadReports(ctx context.Context) (map[string]storageReport, error) {
	var rows []storageReport
	if err := s.db.WithContext(ctx).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := map[string]storageReport{}
	for _, r := range rows {
		out[r.Kind] = r
	}
	return out, nil
}

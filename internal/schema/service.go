package schema

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

type Version struct {
	Version int       `json:"version"`
	Hash    string    `json:"hash"`
	Author  string    `json:"author"`
	At      time.Time `json:"at"`
	Verdict Verdict   `json:"verdict"`
	YAML    string    `json:"yaml"`
}

type LoadOptions struct {
	DryRun          bool
	ConfirmBreaking bool
	Author          string
}

type Result struct {
	OK           bool       `json:"ok"`
	Errors       []Issue    `json:"errors"`
	Diff         DiffResult `json:"diff"`
	Version      int        `json:"version,omitempty"`
	NeedsConfirm bool       `json:"needsConfirm,omitempty"`
	// Warnings name what the schema asks for that the engine does not do yet. They never block a push.
	Warnings []Issue `json:"warnings,omitempty"`
	Message  string  `json:"message"`
	// Unsaved means the schema is fine but the store would not take it, so nothing changed.
	Unsaved bool `json:"-"`
}

// Repository keeps schema versions so they survive a restart.
type Repository interface {
	SaveSchema(ctx context.Context, v Version) error
	Schemas(ctx context.Context) ([]Version, error)
}

// Service keeps the versions in memory and the active one compiled.
type Service struct {
	repo     Repository
	mu       sync.RWMutex
	versions []Version
	cur      atomic.Pointer[Compiled]
	now      func() time.Time
}

func NewService() *Service { return &Service{now: time.Now} }

// Open restores the recorded versions from repo, activates the latest, and records every later push
// there. A stored schema this engine cannot read is an error: serving without it would reject every
// request, and the operator should know why.
func Open(ctx context.Context, repo Repository) (*Service, error) {
	s := NewService()
	versions, err := repo.Schemas(ctx)
	if err != nil {
		return nil, err
	}
	s.repo, s.versions = repo, versions
	if len(versions) == 0 {
		return s, nil
	}
	v := versions[len(versions)-1]
	parsed, err := Parse([]byte(v.YAML))
	if err != nil {
		return nil, fmt.Errorf("stored schema version %d: %w", v.Version, err)
	}
	c, err := Compile(parsed, v.Version, v.Hash)
	if err != nil {
		return nil, fmt.Errorf("stored schema version %d: %w", v.Version, err)
	}
	s.cur.Store(c)
	return s, nil
}

// Compiled returns the active schema, read when needed (nil before the first push).
func (s *Service) Compiled() *Compiled { return s.cur.Load() }

func (s *Service) Current() (Version, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.versions) == 0 {
		return Version{}, false
	}
	return s.versions[len(s.versions)-1], true
}

// History returns the versions, newest first.
func (s *Service) History() []Version {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Version, len(s.versions))
	for i, v := range s.versions {
		out[len(s.versions)-1-i] = v
	}
	return out
}

// Load validates a schema and, unless DryRun, activates it as the next version.
// A breaking change needs ConfirmBreaking. An unchanged schema creates no new version.
func (s *Service) Load(yamlText []byte, o LoadOptions) Result {
	parsed, err := Parse(yamlText)
	if err != nil {
		return Result{Errors: []Issue{{Message: err.Error()}}, Diff: DiffResult{Verdict: VerdictNone, Changes: []string{}}, Message: "could not parse the schema"}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var current *Schema
	var cur Version
	if n := len(s.versions); n > 0 {
		cur = s.versions[n-1]
		current = s.cur.Load().Schema
	}
	diff := Diff(current, parsed)

	if issues := Validate(parsed); len(issues) > 0 {
		return Result{Errors: issues, Diff: diff, Message: plural(len(issues), "validation error")}
	}
	if o.DryRun {
		return Result{OK: true, Errors: []Issue{}, Diff: diff, Message: "dry run: nothing was changed"}
	}
	if current != nil && diff.Verdict == VerdictNone {
		return Result{OK: true, Errors: []Issue{}, Diff: diff, Version: cur.Version, Message: "unchanged: no new version"}
	}
	if current != nil && diff.Verdict == VerdictBreaking && !o.ConfirmBreaking {
		return Result{
			Errors: []Issue{}, Diff: diff, NeedsConfirm: true,
			Message: "breaking change: stored data must be re-imported and similarity recomputed, or who may see items changes. Confirm to apply.",
		}
	}

	v := Version{
		Version: cur.Version + 1,
		Hash:    Hash(parsed),
		Author:  o.Author,
		At:      s.now().UTC(),
		Verdict: diff.Verdict,
		YAML:    string(yamlText),
	}
	compiled, err := Compile(parsed, v.Version, v.Hash)
	if err != nil {
		return Result{Errors: []Issue{{Message: err.Error()}}, Diff: diff, Message: fmt.Sprintf("could not compile the schema: %v", err)}
	}
	if s.repo != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.repo.SaveSchema(ctx, v); err != nil {
			return Result{Unsaved: true, Errors: []Issue{{Message: "the schema could not be saved: " + err.Error()}}, Diff: diff, Message: "not applied: the schema could not be saved"}
		}
	}
	s.versions = append(s.versions, v)
	s.cur.Store(compiled)
	return Result{OK: true, Errors: []Issue{}, Diff: diff, Version: v.Version, Message: "applied as version " + itoa(v.Version)}
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return itoa(n) + " " + noun + "s"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

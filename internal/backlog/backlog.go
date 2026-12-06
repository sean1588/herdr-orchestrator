// Package backlog adapts a directory of Markdown task files to work intake.
//
// One file is one task, directly in the directory. The key is the file name
// without its .md suffix. Names starting with "." and names that do not end
// in .md are ignored. A file opens with a YAML front matter block: a line
// that is exactly "---", then YAML, then a line that is exactly "---". Every
// byte after that closing line is the body.
//
// title is a required non-empty string. status is required and is one of
// draft, ready, held, or done. depends_on is an optional list of keys. Any
// other field is the caller's and is preserved across writes.
//
// List returns ready tasks whose dependencies are all done. A file that does
// not parse is logged and skipped. Acknowledge moves ready to held and leaves
// every other status untouched, so acknowledging a completed task stays done.
// Complete sets status to done and records the comment in result.
package backlog

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/sean1588/herdr-orchestrator/internal/source"
	"gopkg.in/yaml.v3"
)

const (
	statusDraft = "draft"
	statusReady = "ready"
	statusHeld  = "held"
	statusDone  = "done"
)

// Source reads and updates one directory of Markdown task files.
// Writes are serialized. A nil logger is silent.
type Source struct {
	dir string
	log *slog.Logger
	mu  sync.Mutex
}

var _ source.Source = (*Source)(nil)

// New binds a Source to dir. log receives tasks held for unmet dependencies
// and files that do not parse.
func New(dir string, log *slog.Logger) *Source {
	return &Source{dir: dir, log: log}
}

// List returns, sorted, the keys of ready tasks whose dependencies are all
// done. selector is ignored. A file that does not parse is logged and skipped.
func (s *Source) List(ctx context.Context, _ source.Selector) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", s.dir, err)
	}
	tasks := make(map[string]taskFile)
	var keys []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !taskFilename(name) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, name))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		tf, err := parse(data)
		if err != nil {
			s.warn("skipping task file", "file", name, "reason", err.Error())
			continue
		}
		key := strings.TrimSuffix(name, ".md")
		tasks[key] = tf
		keys = append(keys, key)
	}
	sort.Strings(keys)
	ready := make([]string, 0)
	for _, key := range keys {
		tf := tasks[key]
		if tf.status != statusReady {
			continue
		}
		waiting := unmet(tasks, tf.deps)
		if len(waiting) > 0 {
			s.info("task waiting on dependencies", "task", key, "waiting_on", waiting)
			continue
		}
		ready = append(ready, key)
	}
	return ready, nil
}

// Get returns the task title and body. The body is every byte after the
// closing front matter line. A key that is empty, starts with ".", or is not
// a single path element is rejected before the filesystem is touched.
func (s *Source) Get(ctx context.Context, key string) (*source.Item, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validKey(key); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(s.path(key))
	if err != nil {
		return nil, fmt.Errorf("read %s.md: %w", key, err)
	}
	tf, err := parse(data)
	if err != nil {
		return nil, fmt.Errorf("parse %s.md: %w", key, err)
	}
	return &source.Item{Key: key, Title: tf.title, Body: tf.body}, nil
}

// Acknowledge sets a ready task to held. Any other status is left byte for
// byte untouched, so Acknowledge after Complete does not reopen the task.
// selector is ignored.
func (s *Source) Acknowledge(ctx context.Context, key string, _ source.Selector) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validKey(key); err != nil {
		return err
	}
	return s.rewrite(key, func(tf *taskFile) bool {
		if tf.status != statusReady {
			return false
		}
		setScalar(tf.mapping(), "status", statusHeld)
		return true
	})
}

// Complete sets status to done and result to comment, from any status.
// A second call with the same comment leaves the file bytes unchanged.
func (s *Source) Complete(ctx context.Context, key, comment string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validKey(key); err != nil {
		return err
	}
	return s.rewrite(key, func(tf *taskFile) bool {
		m := tf.mapping()
		setScalar(m, "status", statusDone)
		setScalar(m, "result", comment)
		return true
	})
}

func (s *Source) rewrite(key string, mutate func(*taskFile) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.path(key)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s.md: %w", key, err)
	}
	tf, err := parse(data)
	if err != nil {
		return fmt.Errorf("parse %s.md: %w", key, err)
	}
	if !mutate(&tf) {
		return nil
	}
	next, err := encode(tf.doc, tf.body)
	if err != nil {
		return fmt.Errorf("encode %s.md: %w", key, err)
	}
	if bytes.Equal(next, data) {
		return nil
	}
	if err := atomicWrite(s.dir, path, next); err != nil {
		return fmt.Errorf("write %s.md: %w", key, err)
	}
	return nil
}

func (s *Source) path(key string) string {
	return filepath.Join(s.dir, key+".md")
}

func (s *Source) info(msg string, args ...any) {
	if s.log != nil {
		s.log.Info(msg, args...)
	}
}

func (s *Source) warn(msg string, args ...any) {
	if s.log != nil {
		s.log.Warn(msg, args...)
	}
}

// taskFilename reports whether name is a task file in the backlog directory.
func taskFilename(name string) bool {
	return strings.HasSuffix(name, ".md") && !strings.HasPrefix(name, ".")
}

// validKey rejects keys that would leave the backlog directory.
func validKey(key string) error {
	if key == "" || strings.HasPrefix(key, ".") || filepath.Base(key) != key {
		return fmt.Errorf("invalid backlog key %q", key)
	}
	return nil
}

// unmet returns dependency keys that name no parsed file or name a file
// whose status is not done. Order follows deps.
func unmet(tasks map[string]taskFile, deps []string) []string {
	var waiting []string
	for _, dep := range deps {
		other, ok := tasks[dep]
		if !ok || other.status != statusDone {
			waiting = append(waiting, dep)
		}
	}
	return waiting
}

type taskFile struct {
	title  string
	status string
	deps   []string
	body   string
	doc    *yaml.Node
}

func (tf *taskFile) mapping() *yaml.Node {
	return tf.doc.Content[0]
}

// splitFrontMatter returns the YAML between the opening and closing "---"
// lines and the body, which is every byte after the closing line.
func splitFrontMatter(data []byte) (front []byte, body string, err error) {
	const line = "---"
	if !bytes.HasPrefix(data, []byte(line+"\n")) {
		return nil, "", fmt.Errorf("no front matter")
	}
	rest := data[len(line)+1:]
	off := 0
	for off <= len(rest) {
		nl := bytes.IndexByte(rest[off:], '\n')
		var text []byte
		next := len(rest)
		if nl >= 0 {
			text = rest[off : off+nl]
			next = off + nl + 1
		} else {
			text = rest[off:]
		}
		if string(text) == line {
			if nl >= 0 {
				return rest[:off], string(rest[next:]), nil
			}
			return rest[:off], "", nil
		}
		if nl < 0 {
			break
		}
		off = next
	}
	return nil, "", fmt.Errorf("no front matter")
}

func parse(data []byte) (taskFile, error) {
	front, body, err := splitFrontMatter(data)
	if err != nil {
		return taskFile{}, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(front, &doc); err != nil {
		return taskFile{}, fmt.Errorf("invalid YAML: %w", err)
	}
	m, err := mappingOf(&doc)
	if err != nil {
		return taskFile{}, err
	}
	title, err := titleOf(m)
	if err != nil {
		return taskFile{}, err
	}
	status, err := statusOf(m)
	if err != nil {
		return taskFile{}, err
	}
	deps, err := depsOf(m)
	if err != nil {
		return taskFile{}, err
	}
	return taskFile{title: title, status: status, deps: deps, body: body, doc: &doc}, nil
}

func mappingOf(doc *yaml.Node) (*yaml.Node, error) {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("front matter must be a mapping")
	}
	return doc.Content[0], nil
}

func titleOf(m *yaml.Node) (string, error) {
	n := field(m, "title")
	if n == nil || n.Tag == "!!null" {
		return "", fmt.Errorf("missing title")
	}
	if n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
		return "", fmt.Errorf("title must be a string")
	}
	if n.Value == "" {
		return "", fmt.Errorf("missing title")
	}
	return n.Value, nil
}

func statusOf(m *yaml.Node) (string, error) {
	n := field(m, "status")
	if n == nil || n.Tag == "!!null" {
		return "", fmt.Errorf("missing status")
	}
	if n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
		return "", fmt.Errorf("unknown status %q", n.Value)
	}
	switch n.Value {
	case statusDraft, statusReady, statusHeld, statusDone:
		return n.Value, nil
	default:
		return "", fmt.Errorf("unknown status %q", n.Value)
	}
}

func depsOf(m *yaml.Node) ([]string, error) {
	n := field(m, "depends_on")
	if n == nil {
		return nil, nil
	}
	if n.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("depends_on must be a list of keys")
	}
	deps := make([]string, 0, len(n.Content))
	for _, item := range n.Content {
		if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
			return nil, fmt.Errorf("depends_on must be a list of keys")
		}
		deps = append(deps, item.Value)
	}
	return deps, nil
}

func field(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		k := m.Content[i]
		if k.Kind == yaml.ScalarNode && k.Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func setScalar(m *yaml.Node, key, value string) {
	scalar := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
	for i := 0; i+1 < len(m.Content); i += 2 {
		k := m.Content[i]
		if k.Kind == yaml.ScalarNode && k.Value == key {
			m.Content[i+1] = scalar
			return
		}
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		scalar,
	)
}

func encode(doc *yaml.Node, body string) ([]byte, error) {
	payload, err := yaml.Marshal(doc)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Grow(len(payload) + len(body) + 8)
	buf.WriteString("---\n")
	buf.Write(payload)
	if len(payload) == 0 || payload[len(payload)-1] != '\n' {
		buf.WriteByte('\n')
	}
	buf.WriteString("---\n")
	buf.WriteString(body)
	return buf.Bytes(), nil
}

// atomicWrite replaces path by renaming a temporary file in dir. The temporary
// name starts with "." so a crash leaves a file List ignores.
func atomicWrite(dir, path string, data []byte) error {
	f, err := os.CreateTemp(dir, ".backlog-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

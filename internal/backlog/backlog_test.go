package backlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sean1588/herdr-orchestrator/internal/source"
	"gopkg.in/yaml.v3"
)

func TestList(t *testing.T) {
	held := func(task string, waiting ...string) logHeld {
		return logHeld{Task: task, WaitingOn: waiting}
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  []string
		held  []logHeld
		skips []logSkip
	}{
		{
			name: "frontier",
			files: map[string]string{
				"add-login.md":      md("Add login", statusReady, nil),
				"ship-form.md":      md("Ship form", statusReady, []string{"user-model"}),
				"needs-draft.md":    md("Needs draft", statusReady, []string{"wip"}),
				"needs-missing.md":  md("Needs missing", statusReady, []string{"no-such"}),
				"wip.md":            md("Wip", statusDraft, nil),
				"paused.md":         md("Paused", statusHeld, nil),
				"user-model.md":     md("User model", statusDone, nil),
				"scratch.md":        "this is not a task\n",
				"notes.txt":         md("Notes", statusReady, nil),
				".add-login.md.tmp": md("Temp", statusReady, nil),
				".hidden.md":        md("Hidden", statusReady, nil),
			},
			want:  []string{"add-login", "ship-form"},
			held:  []logHeld{held("needs-draft", "wip"), held("needs-missing", "no-such")},
			skips: []logSkip{{File: "scratch.md", Reason: "no front matter"}},
		},
		{
			name: "partial dependencies stay back",
			files: map[string]string{
				"later.md":    md("Later", statusReady, []string{"done-one", "wip", "ghost"}),
				"done-one.md": md("Done", statusDone, nil),
				"wip.md":      md("Wip", statusDraft, nil),
			},
			want: []string{},
			held: []logHeld{held("later", "wip", "ghost")},
		},
		{
			name: "chain",
			files: map[string]string{
				"base.md": md("Base", statusDone, nil),
				"mid.md":  md("Mid", statusReady, []string{"base"}),
				"tip.md":  md("Tip", statusReady, []string{"mid"}),
			},
			want: []string{"mid"},
			held: []logHeld{held("tip", "mid")},
		},
		{
			name: "cycle is never discoverable",
			files: map[string]string{
				"a.md": md("A", statusReady, []string{"b"}),
				"b.md": md("B", statusReady, []string{"a"}),
			},
			want: []string{},
			held: []logHeld{held("a", "b"), held("b", "a")},
		},
		{
			name: "empty dependency list is ready",
			files: map[string]string{
				"listed.md": "---\ntitle: Listed\nstatus: ready\ndepends_on: []\n---\n",
			},
			want: []string{"listed"},
		},
		{
			name: "bad files are skipped",
			files: map[string]string{
				"ok.md":             md("Ok", statusReady, nil),
				"broken-yaml.md":    "---\ntitle: [\n---\n",
				"missing-title.md":  "---\nstatus: ready\n---\n",
				"empty-title.md":    "---\ntitle: \"\"\nstatus: ready\n---\n",
				"missing-status.md": "---\ntitle: Add login\n---\n",
				"unknown-status.md": "---\ntitle: Add login\nstatus: archived\n---\n",
				"bad-deps.md":       "---\ntitle: Add login\nstatus: ready\ndepends_on: user-model\n---\n",
				"not-a-mapping.md":  "---\n- just a list\n---\n",
			},
			want: []string{"ok"},
			skips: []logSkip{
				{File: "bad-deps.md", Reason: "depends_on must be a list of keys"},
				{File: "broken-yaml.md", Reason: "invalid YAML"},
				{File: "empty-title.md", Reason: "missing title"},
				{File: "missing-status.md", Reason: "missing status"},
				{File: "missing-title.md", Reason: "missing title"},
				{File: "not-a-mapping.md", Reason: "front matter must be a mapping"},
				{File: "unknown-status.md", Reason: `unknown status "archived"`},
			},
		},
		{
			name: "empty directory",
			want: []string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeTree(t, tc.files)
			// A directory whose name looks like a task is not a task, and it
			// must not fail the poll. Nothing under it is discovered.
			nested := filepath.Join(dir, "nested.md")
			if err := os.Mkdir(nested, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(nested, "hidden.md"), []byte(md("Hidden", statusReady, nil)), 0o644); err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			s := New(dir, slog.New(slog.NewJSONHandler(&buf, nil)))
			ctx := context.Background()
			got, err := s.List(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("List = %v, want %v", got, tc.want)
			}
			assertLogs(t, &buf, tc.held, tc.skips)

			silent := New(dir, nil)
			again, err := silent.List(ctx, source.Selector{"label": "nope", "status": 3})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(again, tc.want) {
				t.Fatalf("selector List = %v, want %v", again, tc.want)
			}
		})
	}
}

func TestListMissingDir(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "missing"), nil)
	if _, err := s.List(context.Background(), nil); err == nil {
		t.Fatal("expected an error")
	}
}

func TestGet(t *testing.T) {
	const multi = "## Problem\n\nThe form rejects empty passwords.\n\n---\n\nShip a server-side check.\n"
	for _, tc := range []struct {
		name  string
		file  string
		title string
		body  string
	}{
		{
			name:  "bytes after the closer",
			file:  "---\ntitle: Add login\nstatus: ready\n---\n" + multi,
			title: "Add login",
			body:  multi,
		},
		{
			name:  "no trailing newline",
			file:  "---\ntitle: Add login\nstatus: draft\n---\nline",
			title: "Add login",
			body:  "line",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeTree(t, map[string]string{"add-login.md": tc.file})
			item, err := New(dir, nil).Get(context.Background(), "add-login")
			if err != nil {
				t.Fatal(err)
			}
			if item.Key != "add-login" || item.Title != tc.title || item.Body != tc.body {
				t.Fatalf("item = %+v", item)
			}
		})
	}

	dir := writeTree(t, map[string]string{
		"scratch.md":        "nope\n",
		"missing-title.md":  "---\nstatus: ready\n---\n",
		"unknown-status.md": "---\ntitle: Add login\nstatus: archived\n---\n",
		"broken-yaml.md":    "---\ntitle: [\n---\n",
	})
	s := New(dir, nil)
	ctx := context.Background()
	for _, key := range []string{"scratch", "missing-title", "unknown-status", "broken-yaml", "absent"} {
		t.Run(key, func(t *testing.T) {
			if _, err := s.Get(ctx, key); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestInvalidKeyBeforeFilesystem(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	s := New(dir, nil)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		key  string
	}{
		{"empty", ""},
		{"dot", ".hidden"},
		{"parent", "../x"},
		{"slash", "a/b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.Get(ctx, tc.key); !isKeyErr(err) {
				t.Fatalf("Get err = %v", err)
			}
			if err := s.Acknowledge(ctx, tc.key, nil); !isKeyErr(err) {
				t.Fatalf("Acknowledge err = %v", err)
			}
			if err := s.Complete(ctx, tc.key, "implemented: yes"); !isKeyErr(err) {
				t.Fatalf("Complete err = %v", err)
			}
		})
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("filesystem touched: %v", err)
	}
}

func TestAcknowledge(t *testing.T) {
	for _, status := range []string{statusReady, statusDone, statusHeld, statusDraft} {
		t.Run(status, func(t *testing.T) {
			const body = "Keep me.\n"
			original := []byte("---\ntitle: Add login\nstatus: " + status + "\n---\n" + body)
			dir := t.TempDir()
			path := filepath.Join(dir, "add-login.md")
			if err := os.WriteFile(path, original, 0o644); err != nil {
				t.Fatal(err)
			}
			err := New(dir, nil).Acknowledge(context.Background(), "add-login", source.Selector{"label": "other"})
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if status != statusReady {
				if !bytes.Equal(got, original) {
					t.Fatalf("bytes changed:\n%s", got)
				}
				assertNoDotfiles(t, dir)
				return
			}
			if bytes.Equal(got, original) {
				t.Fatal("ready file was not updated")
			}
			assertStatus(t, got, statusHeld)
			if string(bodyOf(t, got)) != body {
				t.Fatalf("body = %q", bodyOf(t, got))
			}
			assertNoDotfiles(t, dir)
		})
	}
}

func TestCompleteOrderAndIdempotence(t *testing.T) {
	const comment = "implemented: yes"
	start := md("Add login", statusReady, nil)
	for _, tc := range []struct {
		name string
		ops  []string
	}{
		{"complete then acknowledge", []string{"complete", "acknowledge"}},
		{"acknowledge then complete", []string{"acknowledge", "complete"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeTree(t, map[string]string{"add-login.md": start})
			s := New(dir, nil)
			ctx := context.Background()
			var afterComplete []byte
			for _, op := range tc.ops {
				switch op {
				case "complete":
					if err := s.Complete(ctx, "add-login", comment); err != nil {
						t.Fatal(err)
					}
					afterComplete = readFile(t, filepath.Join(dir, "add-login.md"))
				case "acknowledge":
					before := readFile(t, filepath.Join(dir, "add-login.md"))
					if err := s.Acknowledge(ctx, "add-login", nil); err != nil {
						t.Fatal(err)
					}
					after := readFile(t, filepath.Join(dir, "add-login.md"))
					if afterComplete != nil && !bytes.Equal(before, after) {
						t.Fatal("Acknowledge changed a completed file")
					}
				}
			}
			got := readFile(t, filepath.Join(dir, "add-login.md"))
			assertStatus(t, got, statusDone)
			if gotResult(t, got) != comment {
				t.Fatalf("result = %q", gotResult(t, got))
			}
			assertNoDotfiles(t, dir)
		})
	}

	for _, comment := range []string{"implemented: yes", ""} {
		t.Run(fmt.Sprintf("twice %q", comment), func(t *testing.T) {
			dir := writeTree(t, map[string]string{"add-login.md": start})
			s := New(dir, nil)
			ctx := context.Background()
			if err := s.Complete(ctx, "add-login", comment); err != nil {
				t.Fatal(err)
			}
			first := readFile(t, filepath.Join(dir, "add-login.md"))
			if err := s.Complete(ctx, "add-login", comment); err != nil {
				t.Fatal(err)
			}
			second := readFile(t, filepath.Join(dir, "add-login.md"))
			if !bytes.Equal(first, second) {
				t.Fatalf("second complete changed bytes:\n%s\n---\n%s", first, second)
			}
			assertStatus(t, second, statusDone)
			if gotResult(t, second) != comment {
				t.Fatalf("result = %q", gotResult(t, second))
			}
			assertNoDotfiles(t, dir)
		})
	}

	for _, status := range []string{statusDraft, statusHeld, statusDone} {
		t.Run("from "+status, func(t *testing.T) {
			dir := writeTree(t, map[string]string{"add-login.md": md("Add login", status, nil)})
			if err := New(dir, nil).Complete(context.Background(), "add-login", comment); err != nil {
				t.Fatal(err)
			}
			got := readFile(t, filepath.Join(dir, "add-login.md"))
			assertStatus(t, got, statusDone)
			if gotResult(t, got) != comment {
				t.Fatalf("result = %q", gotResult(t, got))
			}
		})
	}
}

func TestWritePreservesExtraFieldAndBody(t *testing.T) {
	const body = "## Problem\n\nThe form rejects empty passwords.\n\n---\n\nShip a server-side check.\n"
	original := "---\nestimate: 3\ntitle: Add login\nstatus: ready\n---\n" + body
	dir := writeTree(t, map[string]string{"add-login.md": original})
	s := New(dir, nil)
	ctx := context.Background()
	path := filepath.Join(dir, "add-login.md")

	if err := s.Acknowledge(ctx, "add-login", nil); err != nil {
		t.Fatal(err)
	}
	afterAck := readFile(t, path)
	assertPreserved(t, afterAck, body, []string{"estimate", "title", "status"}, statusHeld, "")

	if err := s.Complete(ctx, "add-login", "implemented: yes"); err != nil {
		t.Fatal(err)
	}
	afterDone := readFile(t, path)
	assertPreserved(t, afterDone, body, []string{"estimate", "title", "status", "result"}, statusDone, "implemented: yes")
	assertNoDotfiles(t, dir)

	fresh := writeTree(t, map[string]string{"add-login.md": original})
	if err := New(fresh, nil).Complete(ctx, "add-login", "implemented: yes"); err != nil {
		t.Fatal(err)
	}
	assertPreserved(t, readFile(t, filepath.Join(fresh, "add-login.md")), body, []string{"estimate", "title", "status", "result"}, statusDone, "implemented: yes")
	assertNoDotfiles(t, fresh)
}

func TestCancelledContext(t *testing.T) {
	dir := writeTree(t, map[string]string{"add-login.md": md("Add login", statusReady, nil)})
	path := filepath.Join(dir, "add-login.md")
	before := readFile(t, path)
	s := New(dir, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		fn   func(context.Context) error
	}{
		{"list", func(ctx context.Context) error {
			_, err := s.List(ctx, nil)
			return err
		}},
		{"get", func(ctx context.Context) error {
			_, err := s.Get(ctx, "add-login")
			return err
		}},
		{"acknowledge", func(ctx context.Context) error {
			return s.Acknowledge(ctx, "add-login", nil)
		}},
		{"complete", func(ctx context.Context) error {
			return s.Complete(ctx, "add-login", "implemented: yes")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.fn(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	if !bytes.Equal(before, readFile(t, path)) {
		t.Fatal("cancelled calls changed the file")
	}
}

func md(title, status string, deps []string) string {
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "title: %s\n", title)
	fmt.Fprintf(&b, "status: %s\n", status)
	if deps != nil {
		fmt.Fprintf(&b, "depends_on: [%s]\n", strings.Join(deps, ", "))
	}
	b.WriteString("---\nWork.\n")
	return b.String()
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func isKeyErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "invalid backlog key")
}

func assertNoDotfiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			t.Errorf("leftover temp file %s", entry.Name())
		}
	}
}

func bodyOf(t *testing.T, data []byte) []byte {
	t.Helper()
	if !bytes.HasPrefix(data, []byte("---\n")) {
		t.Fatalf("file does not open with front matter:\n%s", data)
	}
	rest := data[len("---\n"):]
	const close = "\n---\n"
	i := bytes.Index(rest, []byte(close))
	if i < 0 {
		t.Fatalf("no closing front matter line:\n%s", data)
	}
	return rest[i+len(close):]
}

func frontMapping(t *testing.T, data []byte) *yaml.Node {
	t.Helper()
	rest := data[len("---\n"):]
	i := bytes.Index(rest, []byte("\n---\n"))
	if i < 0 {
		t.Fatalf("no closing front matter line:\n%s", data)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(rest[:i], &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		t.Fatalf("front matter = %+v", doc)
	}
	return doc.Content[0]
}

func assertStatus(t *testing.T, data []byte, status string) {
	t.Helper()
	n := field(frontMapping(t, data), "status")
	if n == nil || n.Value != status {
		t.Fatalf("status = %v, want %s", n, status)
	}
}

func gotResult(t *testing.T, data []byte) string {
	t.Helper()
	n := field(frontMapping(t, data), "result")
	if n == nil {
		t.Fatal("missing result")
	}
	return n.Value
}

func assertPreserved(t *testing.T, data []byte, body string, keys []string, status, result string) {
	t.Helper()
	if string(bodyOf(t, data)) != body {
		t.Fatalf("body = %q", bodyOf(t, data))
	}
	m := frontMapping(t, data)
	var got []string
	for i := 0; i+1 < len(m.Content); i += 2 {
		got = append(got, m.Content[i].Value)
	}
	if !reflect.DeepEqual(got, keys) {
		t.Fatalf("fields = %v, want %v", got, keys)
	}
	estimate := field(m, "estimate")
	if estimate == nil || estimate.Tag != "!!int" || estimate.Value != "3" {
		t.Fatalf("estimate = %+v", estimate)
	}
	if st := field(m, "status"); st == nil || st.Value != status {
		t.Fatalf("status = %+v", st)
	}
	if result == "" {
		return
	}
	if res := field(m, "result"); res == nil || res.Value != result {
		t.Fatalf("result = %+v", res)
	}
}

type logHeld struct {
	Task      string   `json:"task"`
	WaitingOn []string `json:"waiting_on"`
}

type logSkip struct {
	File   string
	Reason string
}

func assertLogs(t *testing.T, buf *bytes.Buffer, wantHeld []logHeld, wantSkips []logSkip) {
	t.Helper()
	dec := json.NewDecoder(buf)
	var gotHeld []logHeld
	var gotSkips []logSkip
	for dec.More() {
		var rec struct {
			Level     string   `json:"level"`
			Msg       string   `json:"msg"`
			Task      string   `json:"task"`
			WaitingOn []string `json:"waiting_on"`
			File      string   `json:"file"`
			Reason    string   `json:"reason"`
		}
		if err := dec.Decode(&rec); err != nil {
			t.Fatal(err)
		}
		switch rec.Level {
		case "INFO":
			if rec.Msg != "task waiting on dependencies" {
				t.Fatalf("info msg %q", rec.Msg)
			}
			gotHeld = append(gotHeld, logHeld{Task: rec.Task, WaitingOn: rec.WaitingOn})
		case "WARN":
			if rec.Msg != "skipping task file" {
				t.Fatalf("warn msg %q", rec.Msg)
			}
			gotSkips = append(gotSkips, logSkip{File: rec.File, Reason: rec.Reason})
		default:
			t.Fatalf("unexpected record level %s", rec.Level)
		}
	}
	if !reflect.DeepEqual(gotHeld, wantHeld) {
		t.Fatalf("held = %+v, want %+v", gotHeld, wantHeld)
	}
	if len(gotSkips) != len(wantSkips) {
		t.Fatalf("skips = %+v, want %+v", gotSkips, wantSkips)
	}
	for i, want := range wantSkips {
		if gotSkips[i].File != want.File || !strings.Contains(gotSkips[i].Reason, want.Reason) {
			t.Fatalf("skip %d = %+v, want %+v", i, gotSkips[i], want)
		}
	}
}

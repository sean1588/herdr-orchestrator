package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/sean1588/herdr-orchestrator/internal/proc"
)

func TestBranchHead(t *testing.T) {
	exit1 := exitStatus(t, 1)
	exit128 := exitStatus(t, 128)
	tests := []struct {
		name    string
		stdout  string
		runErr  error
		want    string
		wantErr bool
	}{
		{name: "prints the commit", stdout: "abc123\n", want: "abc123"},
		{name: "missing branch", runErr: exit1, want: ""},
		{name: "not a repository", runErr: exit128, wantErr: true},
		{name: "runner error", runErr: errors.New("git exploded"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &proc.Fake{Responder: func(proc.Call) ([]byte, error) {
				return []byte(tt.stdout), tt.runErr
			}}
			got, err := New(fake).BranchHead(context.Background(), "/repo", "agent/issue-7")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("BranchHead = %q, want error", got)
				}
			} else if err != nil {
				t.Fatalf("BranchHead: %v", err)
			} else if got != tt.want {
				t.Errorf("BranchHead = %q, want %q", got, tt.want)
			}
			if len(fake.Calls) != 1 {
				t.Fatalf("calls = %d, want 1", len(fake.Calls))
			}
			call := fake.Calls[0]
			if call.Dir != "/repo" || call.Name != "git" {
				t.Errorf("call = %+v, want git in /repo", call)
			}
			wantArgs := []string{"rev-parse", "--verify", "--quiet", "refs/heads/agent/issue-7"}
			if !reflect.DeepEqual(call.Args, wantArgs) {
				t.Errorf("args = %v, want %v", call.Args, wantArgs)
			}
		})
	}
}

func TestCommitsAhead(t *testing.T) {
	exit1 := exitStatus(t, 1)
	tests := []struct {
		name     string
		headOut  string
		headErr  error
		countOut string
		countErr error
		want     int
		wantErr  bool
		wantList bool
	}{
		{name: "three commits", headOut: "abc\n", countOut: "3\n", want: 3, wantList: true},
		{name: "branch does not exist", headErr: exit1, want: 0},
		{name: "rev-list fails", headOut: "abc\n", countErr: errors.New("no origin"), wantErr: true, wantList: true},
		{name: "rev-list not a count", headOut: "abc\n", countOut: "nope\n", wantErr: true, wantList: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &proc.Fake{Responder: func(c proc.Call) ([]byte, error) {
				if len(c.Args) > 0 && c.Args[0] == "rev-parse" {
					return []byte(tt.headOut), tt.headErr
				}
				return []byte(tt.countOut), tt.countErr
			}}
			got, err := New(fake).CommitsAhead(context.Background(), "/repo", "main", "agent/issue-7")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("CommitsAhead = %d, want error", got)
				}
			} else if err != nil {
				t.Fatalf("CommitsAhead: %v", err)
			} else if got != tt.want {
				t.Errorf("CommitsAhead = %d, want %d", got, tt.want)
			}
			var listed bool
			for _, c := range fake.Calls {
				if len(c.Args) > 0 && c.Args[0] == "rev-list" {
					listed = true
					want := []string{"rev-list", "--count", "origin/main..refs/heads/agent/issue-7"}
					if !reflect.DeepEqual(c.Args, want) {
						t.Errorf("args = %v, want %v", c.Args, want)
					}
				}
			}
			if listed != tt.wantList {
				t.Errorf("rev-list called = %v, want %v", listed, tt.wantList)
			}
		})
	}
}

func TestLocal_RealRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	gitCmd := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t.t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t.t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitCmd("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd("add", "f")
	gitCmd("commit", "--no-gpg-sign", "-m", "base")
	gitCmd("update-ref", "refs/remotes/origin/main", "HEAD")

	g := New(proc.New())
	ctx := context.Background()
	head, err := g.BranchHead(ctx, dir, "agent/issue-1")
	if err != nil {
		t.Fatalf("missing BranchHead: %v", err)
	}
	if head != "" {
		t.Errorf("missing BranchHead = %q, want empty", head)
	}
	ahead, err := g.CommitsAhead(ctx, dir, "main", "agent/issue-1")
	if err != nil {
		t.Fatalf("missing CommitsAhead: %v", err)
	}
	if ahead != 0 {
		t.Errorf("missing CommitsAhead = %d, want 0", ahead)
	}

	gitCmd("checkout", "-b", "agent/issue-1")
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("more\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd("add", "f")
	gitCmd("commit", "--no-gpg-sign", "-m", "more")

	head, err = g.BranchHead(ctx, dir, "agent/issue-1")
	if err != nil || head == "" {
		t.Fatalf("BranchHead = %q, %v", head, err)
	}
	ahead, err = g.CommitsAhead(ctx, dir, "main", "agent/issue-1")
	if err != nil {
		t.Fatalf("CommitsAhead: %v", err)
	}
	if ahead != 1 {
		t.Errorf("CommitsAhead = %d, want 1", ahead)
	}
}

func TestPush(t *testing.T) {
	sentinel := errors.New("rejected")
	tests := []struct {
		name    string
		runErr  error
		wantErr bool
	}{
		{name: "pushes and sets upstream"},
		{name: "runner error is wrapped", runErr: sentinel, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &proc.Fake{Responder: func(proc.Call) ([]byte, error) {
				return nil, tt.runErr
			}}
			err := New(fake).Push(context.Background(), "/repo", "agent/issue-7")
			if tt.wantErr {
				if err == nil {
					t.Fatal("Push succeeded, want error")
				}
				if !errors.Is(err, sentinel) {
					t.Fatalf("Push error %v does not wrap %v", err, sentinel)
				}
			} else if err != nil {
				t.Fatalf("Push: %v", err)
			}
			if len(fake.Calls) != 1 {
				t.Fatalf("calls = %d, want 1", len(fake.Calls))
			}
			call := fake.Calls[0]
			if call.Dir != "/repo" || call.Name != "git" {
				t.Errorf("call = %+v, want git in /repo", call)
			}
			wantArgs := []string{"push", "-u", "origin", "agent/issue-7"}
			if !reflect.DeepEqual(call.Args, wantArgs) {
				t.Errorf("args = %v, want %v", call.Args, wantArgs)
			}
		})
	}
}

func exitStatus(t *testing.T, code int) error {
	t.Helper()
	cmd := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code))
	err := cmd.Run()
	if err == nil {
		t.Fatalf("exit %d returned nil", code)
	}
	return err
}

package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The tests run the real binary, because exit status and what goes to stdout
// or stderr are what callers depend on.
var ditsBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "dits-cli")
	if err != nil {
		panic(err)
	}
	ditsBin = filepath.Join(dir, "dits")
	if out, err := exec.Command("go", "build", "-o", ditsBin, "../../cmd/dits").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type cliProject struct {
	t   *testing.T
	dir string
}

func newProject(t *testing.T) cliProject {
	p := cliProject{t, t.TempDir()}
	p.ok("init", "-p", "ACME")
	return p
}

func (p cliProject) run(args ...string) (stdout, stderr string, err error) {
	var o, e bytes.Buffer
	cmd := exec.Command(ditsBin, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = p.dir, &o, &e
	err = cmd.Run()
	return o.String(), e.String(), err
}

// ok runs a command that must succeed, with nothing on stderr.
func (p cliProject) ok(args ...string) string {
	p.t.Helper()
	out, errOut, err := p.run(args...)
	if err != nil || errOut != "" {
		p.t.Fatalf("dits %s: %v\nstderr: %s", strings.Join(args, " "), err, errOut)
	}
	return out
}

// fails runs a command that must fail, and returns its stderr.
func (p cliProject) fails(args ...string) string {
	p.t.Helper()
	out, errOut, err := p.run(args...)
	if err == nil {
		p.t.Fatalf("dits %s succeeded: %s", strings.Join(args, " "), out)
	}
	if out != "" {
		p.t.Errorf("dits %s failed but wrote to stdout: %s", strings.Join(args, " "), out)
	}
	return errOut
}

func TestUnknownCommandsFail(t *testing.T) {
	p := newProject(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"work", "claim", "ACME-1"}, `unknown command "claim" for "dits work"; did you mean lease?`},
		{[]string{"work", "claim", "ACME-1", "--for", "5m"}, `unknown command "claim"`},
		{[]string{"work", "nonsense"}, `unknown command "nonsense"`},
		{[]string{"meta", "label", "nonsense"}, `unknown command "nonsense" for "dits meta label"`},
		{[]string{"nonsense"}, `unknown command "nonsense"`},
		{[]string{"work", "--nonsense"}, "unknown flag"},
	} {
		if got := p.fails(tc.args...); !strings.Contains(got, tc.want) {
			t.Errorf("%v: got %q, want %q", tc.args, got, tc.want)
		}
	}
	if out := p.ok("work"); !strings.Contains(out, "Available Commands") {
		t.Errorf("dits work: %s", out)
	}
}

func TestErrorsAreShort(t *testing.T) {
	p := newProject(t)
	if got, want := p.fails("work", "show", "ACME-9"), "Error: work item not found: ACME-9\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// A mistake in the call also says how to call it.
	for _, args := range [][]string{{"work", "create"}, {"work", "show"}, {"work", "show", "--nonsense"}} {
		got := p.fails(args...)
		if !strings.Contains(got, "Usage: dits work "+args[1]) || strings.Count(got, "\n") != 3 {
			t.Errorf("%v: %q", args, got)
		}
	}
}

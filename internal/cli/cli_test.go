package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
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

// exits runs a command that must end with the given status. It returns all output.
func (p cliProject) exits(status int, args ...string) string {
	p.t.Helper()
	out, errOut, err := p.run(args...)
	got := 0
	var e *exec.ExitError
	if errors.As(err, &e) {
		got = e.ExitCode()
	} else if err != nil {
		p.t.Fatal(err)
	}
	if got != status {
		p.t.Errorf("dits %s: exit status %d, want %d: %s%s", strings.Join(args, " "), got, status, out, errOut)
	}
	if strings.Contains(errOut, "exit status") {
		p.t.Errorf("dits %s: %s", strings.Join(args, " "), errOut)
	}
	return out + errOut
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
		{[]string{"work", "nonsense", "--help"}, `unknown command "nonsense" for "dits work"`},
		{[]string{"nonsense"}, `unknown command "nonsense"`},
		{[]string{"ready"}, "did you mean dits work ready?"},
		{[]string{"claim", "ACME-1"}, "did you mean dits work lease?"},
		{[]string{"work", "--nonsense"}, "unknown flag"},
	} {
		if got := p.fails(tc.args...); !strings.Contains(got, tc.want) {
			t.Errorf("%v: got %q, want %q", tc.args, got, tc.want)
		}
	}
	if out := p.ok("work"); !strings.Contains(out, "Find work:") || strings.Contains(out, "Additional Commands") {
		t.Errorf("dits work must list every command in a group: %s", out)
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

// json runs a command with --json and decodes its output.
func (p cliProject) json(args ...string) map[string]any {
	p.t.Helper()
	out := p.ok(append(args, "--json")...)
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		p.t.Fatalf("dits %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return v
}

// Every work command must honour --json, since the flag is accepted by all.
func TestJSONOutput(t *testing.T) {
	p := newProject(t)
	if err := os.WriteFile(filepath.Join(p.dir, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	me, _ := p.json("identity", "show")["actor_id"].(string)
	p.ok("meta", "label", "add", "--slug", "bug")
	p.ok("work", "create", "-t", "Other")
	tested := map[string]bool{"list": true, "ready": true, "inbox": true}
	// check runs one command on ACME-1 and returns the given field.
	check := func(field string, args ...string) string {
		t.Helper()
		tested[args[0]] = true
		got := p.json(append([]string{"work"}, args...)...)
		if args[0] != "annotations" && args[0] != "show" && got["id"] != "ACME-2" {
			t.Errorf("%s: id = %v", args[0], got["id"])
		}
		if field == "" {
			return ""
		}
		v, ok := got[field]
		if !ok || v == "" || v == nil {
			t.Errorf("%s: no %s in %v", args[0], field, got)
		}
		s, _ := v.(string)
		return s
	}
	const id = "ACME-2"
	check("title", "create", "-t", "Main <b>")
	check("", "comment", id, "-b", "c")
	check("previous_status", "status", id, "in_progress")
	check("status", "status", id, "open")
	check("priority", "priority", id, "high")
	check("label", "label-add", id, "bug")
	check("label", "label-remove", id, "bug")
	check("actor", "assign", id, me)
	check("actor", "unassign", id, me)
	check("target", "link", id, "blocks", "ACME-1")
	check("target", "unlink", id, "blocks", "ACME-1")
	artifact := check("artifact_id", "attach", id, "f.txt")
	check("path", "download", id, "f.txt", "-o", "copy.txt")
	check("artifact_id", "detach", id, artifact)
	check("lease_id", "lease", id)
	check("lease_expires_at", "lease-renew", id, "--duration", "10m")
	check("attempt_id", "start", id)
	check("lease_expires_at", "checkpoint", id, "-s", "half", "-p", "0.5")
	check("retryable", "fail", id, "--error", "e", "--retryable")
	check("attempt_id", "start", id)
	attempt := check("attempt_id", "complete", id)
	check("eval_id", "eval-complete", id, "--verdict", "pass", "--eval-id", check("eval_id", "eval-request", id, "-s", "s"))
	check("subject", "retain", id, "--subject", attempt, "--subject-kind", "attempt")
	check("subject", "discard", id, "--subject", attempt, "--subject-kind", "attempt")
	check("", "lease-release", id)
	check("blocked", "block", id, "-r", "r")
	check("blocked", "unblock", id)
	check("", "observe", id, "-s", "s")
	check("", "finding", id, "-s", "s")
	check("", "finding-retract", id, "-r", "r")
	check("plan_id", "plan", id, "-s", "s", "--plan", "p")
	check("accepted", "plan-accept", id)
	check("plan_id", "plan", id, "-s", "s", "--plan", "p")
	check("accepted", "plan-reject", id, "--reason", "r")
	check("handoff_id", "handoff", id, "--to", me, "--context", "c")
	check("accepted", "handoff-accept", id)
	check("handoff_id", "handoff", id, "--to", me, "--context", "c")
	check("accepted", "handoff-reject", id, "--reason", "r")
	check("review_id", "review", id, "-s", "s")
	check("verdict", "review-complete", id, "--verdict", "approve")
	check("key", "annotate", id, "k", "v")
	check("k", "annotations", id)
	check("key", "annotate-delete", id, "k")
	check("label", "private-label-add", id, "l")
	check("label", "private-label-remove", id, "l")
	check("status", "close", id)
	check("status", "reopen", id)
	check("Title", "show", id)

	for _, c := range workCmd.Commands() {
		if !tested[c.Name()] {
			t.Errorf("%s: --json is not tested", c.Name())
		}
	}

	out := p.ok("work", "show", id, "--json")
	if !strings.Contains(out, `"Main <b>"`) {
		t.Errorf("title is escaped: %s", out)
	}
	if out := p.ok("work", "show", "ACME-1", "--json"); strings.Contains(out, "null") || strings.Contains(out, "[]") || !strings.Contains(out, `"Blocked": false`) {
		t.Errorf("show has empty fields: %s", out)
	}
	if out := p.exits(4, "work", "list", "--kind", "plan", "--json"); out != "[]\n" {
		t.Errorf("empty list: %q", out)
	}
}

func TestReady(t *testing.T) {
	p := newProject(t)
	ready := func(want string, args ...string) {
		t.Helper()
		var items []struct{ SharedID string }
		if err := json.Unmarshal([]byte(p.ok(append([]string{"work", "ready", "--json"}, args...)...)), &items); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, it := range items {
			got = append(got, it.SharedID)
		}
		slices.Sort(got)
		if s := strings.Join(got, " "); s != want {
			t.Errorf("ready = %q, want %q", s, want)
		}
	}
	for range 4 {
		p.ok("work", "create", "-t", "T")
	}
	p.ok("work", "create", "-t", "T", "-k", "plan")
	ready("ACME-1 ACME-2 ACME-3 ACME-4 ACME-5")
	p.ok("work", "lease", "ACME-1")
	p.ok("work", "block", "ACME-2", "-r", "r")
	p.ok("work", "close", "ACME-3")
	ready("ACME-4 ACME-5")
	ready("ACME-5", "-k", "plan")
	if n := strings.Count(p.ok("work", "ready", "-n", "1"), "ACME-"); n != 1 {
		t.Errorf("-n 1 listed %d", n)
	}
	p.ok("work", "lease-release", "ACME-1")
	ready("ACME-1 ACME-4 ACME-5")
}

func TestTextArguments(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "-t", "T")
	p.ok("work", "lease", "ACME-1")
	p.ok("work", "start", "ACME-1")
	for _, c := range []string{"comment", "checkpoint", "observe", "finding", "review", "block", "complete"} {
		p.ok("work", c, "ACME-1", "text of "+c)
	}
	p.ok("work", "unblock", "ACME-1")
	p.ok("work", "lease", "ACME-1")
	p.ok("work", "start", "ACME-1")
	p.ok("work", "fail", "ACME-1", "broke")

	show := p.ok("work", "show", "ACME-1", "--json")
	for _, c := range []string{"comment", "checkpoint", "observe", "finding", "review"} {
		if !strings.Contains(show, "text of "+c) {
			t.Errorf("%s: text not recorded", c)
		}
	}
	for want, args := range map[string][]string{
		"in quotes":         {"ACME-1", "two", "words"},
		"given twice":       {"ACME-1", "a", "--summary", "b"},
		"missing work":      {},
		`"summary" not set`: {"ACME-1"},
	} {
		if got := p.fails(append([]string{"work", "checkpoint"}, args...)...); !strings.Contains(got, want) {
			t.Errorf("%v: %q, want %q", args, got, want)
		}
	}
}

func TestRefusalsSayWhatToDo(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "-t", "T")
	for want, args := range map[string][]string{
		"lease the item first":      {"start", "ACME-1"},
		"cannot complete: ":         {"complete", "ACME-1"},
		"so none can fail":          {"fail", "ACME-1", "e"},
		"use one of: blocks,":       {"link", "ACME-1", "nonsense", "ACME-1"},
		"use one of: task,":         {"create", "-t", "T", "-k", "nonsense"},
		"use one of: open,":         {"status", "ACME-1", "nonsense"},
		"this project defines none": {"label-add", "ACME-1", "nonsense"},
	} {
		got := p.fails(append([]string{"work"}, args...)...)
		if !strings.Contains(got, want) || strings.Count(got, "\n") != 1 {
			t.Errorf("%v: %q, want one line with %q", args, got, want)
		}
	}
	p.dir = t.TempDir()
	if got := p.fails("work", "list"); !strings.Contains(got, "dits init --project") {
		t.Errorf("no project: %q", got)
	}
}

func TestEveryCommandIsDescribed(t *testing.T) {
	var check func(c *cobra.Command)
	check = func(c *cobra.Command) {
		if c.Short == "" {
			t.Errorf("%s has no description", c.CommandPath())
		}
		for _, sub := range c.Commands() {
			check(sub)
		}
	}
	check(rootCmd)
}

func TestPlanningAndOrder(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "Parent")
	p.ok("work", "create", "Format", "--parent", "ACME-1", "-p", "low")
	p.ok("work", "create", "Table", "--parent", "ACME-1", "--depends-on", "ACME-2", "-p", "critical")
	p.ok("work", "create", "Other")

	ready := p.ok("work", "ready")
	// ACME-2 is low, but holds up a critical item.
	if a, b := strings.Index(ready, "ACME-2"), strings.Index(ready, "ACME-4"); a < 0 || b < a || strings.Count(ready, "ACME-") != 2 {
		t.Errorf("ready:\n%s", ready)
	}
	if out := p.ok("work", "list"); !strings.Contains(out, "Table  (waits for ACME-2)") {
		t.Errorf("list:\n%s", out)
	}
	show := p.ok("work", "show", "ACME-1")
	if !strings.Contains(show, `parent_of ACME-3 "Table" (open)`) || !strings.Contains(show, "by you") {
		t.Errorf("show:\n%s", show)
	}
	if out := p.ok("work", "close", "ACME-2"); !strings.Contains(out, "Now ready: ACME-3\n") {
		t.Errorf("close: %s", out)
	}
}

func TestInbox(t *testing.T) {
	p := newProject(t)
	me, _ := p.json("identity", "show")["actor_id"].(string)
	if out := p.ok("work", "inbox"); !strings.Contains(out, "Nothing is waiting") {
		t.Errorf("empty inbox: %s", out)
	}
	p.ok("work", "create", "Mine")
	p.ok("work", "assign", "ACME-1", me)
	p.ok("work", "create", "Handed over")
	p.ok("work", "handoff", "ACME-2", "--to", me, "--context", "Please finish")
	p.ok("work", "plan", "ACME-2", "-s", "My own plan", "--plan", "p")
	out := p.ok("work", "inbox")
	for _, want := range []string{"Assigned to you", "Please finish", "handoff-accept ACME-2"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "My own plan") {
		t.Errorf("your own plan waits on others, not you:\n%s", out)
	}
	p.ok("work", "handoff-accept", "ACME-2")
	p.ok("work", "close", "ACME-1")
	if out := p.ok("work", "inbox", "--json"); out != "[]\n" {
		t.Errorf("inbox after answering: %s", out)
	}
}

func TestAttemptsTellTheNextWorkerWhatHappened(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "T")
	p.ok("work", "lease", "ACME-1")
	p.ok("work", "start", "ACME-1")
	if out := p.ok("work", "checkpoint", "ACME-1", "Looking"); strings.Contains(out, "%") {
		t.Errorf("checkpoint claims a progress that was not given: %s", out)
	}
	if out := p.ok("work", "fail", "ACME-1", "Out of memory", "--retryable"); !strings.Contains(out, "still hold the lease") {
		t.Errorf("fail: %s", out)
	}
	p.ok("work", "start", "ACME-1")
	p.ok("work", "complete", "ACME-1", "Streamed the file")
	show := p.ok("work", "show", "ACME-1")
	for _, want := range []string{"Out of memory", "Streamed the file"} {
		if !strings.Contains(show, want) {
			t.Errorf("show lacks %q:\n%s", want, show)
		}
	}
	if strings.Contains(show, "Leased by") {
		t.Errorf("complete kept the lease:\n%s", show)
	}
	p.ok("work", "lease-release", "ACME-1") // harmless
}

func TestCompletedWorkSaysHowItIsClosed(t *testing.T) {
	p := newProject(t)
	p.ok("meta", "review-policy", "set", "issue", "1")
	for i, kind := range []string{"task", "issue"} {
		id := []string{"ACME-1", "ACME-2"}[i]
		p.ok("work", "create", "T", "-k", kind)
		p.ok("work", "lease", id)
		p.ok("work", "start", id)
		out := p.ok("work", "complete", id, "done", "--keep-open")
		want := []string{"close it: dits work close ACME-1 (no approval needed)", "needs 1 more approval(s) by others"}[i]
		if !strings.Contains(out, want) || !strings.Contains(p.ok("work", "inbox"), want) {
			t.Errorf("%s: want %q in %s and in the inbox", kind, want, out)
		}
	}
	p.ok("work", "close", "ACME-1")
	p.fails("work", "close", "ACME-2")
	if out := p.ok("work", "inbox"); strings.Contains(out, "ACME-1") {
		t.Errorf("inbox still has a closed item: %s", out)
	}
	if out := p.fails("sync"); !strings.Contains(out, "only on this machine") {
		t.Errorf("sync: %s", out)
	}
}

func TestFractions(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "T")
	for _, v := range []string{"80", "-1", "high", "NaN"} {
		if out := p.fails("work", "finding", "ACME-1", "x", "--confidence="+v); !strings.Contains(out, "0.8 for 80%") {
			t.Errorf("%s: %s", v, out)
		}
	}
	p.ok("work", "finding", "ACME-1", "x", "-c", "1")
}

func TestInterruptedWorkIsFoundAgain(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "T")
	p.ok("work", "lease", "ACME-1")
	p.ok("work", "start", "ACME-1")
	p.ok("work", "checkpoint", "ACME-1", "Found the cause")
	p.ok("work", "lease-release", "ACME-1") // as when the lease runs out
	for _, args := range [][]string{{"inbox"}, {"list"}, {"ready"}, {"show", "ACME-1"}} {
		if out := p.ok(append([]string{"work"}, args...)...); !strings.Contains(strings.ToLower(out), "interrupted") {
			t.Errorf("%v does not say it was interrupted:\n%s", args, out)
		}
	}
	if out := p.ok("work", "lease", "ACME-1"); !strings.Contains(out, "Found the cause") || strings.Contains(out, "work start") {
		t.Errorf("lease: %s", out)
	}
	p.ok("work", "complete", "ACME-1", "Fixed")
	if out := p.exits(4, "work", "ready"); !strings.Contains(out, "every item is finished") {
		t.Errorf("ready: %s", out)
	}
}

func TestDownload(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "T")
	if err := os.WriteFile(filepath.Join(p.dir, "a.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	p.fails("work", "download", "ACME-1")
	p.ok("work", "attach", "ACME-1", "a.txt")
	if out := p.fails("work", "download", "ACME-1"); !strings.Contains(out, "already exists") {
		t.Errorf("overwrote a file: %s", out)
	}
	p.ok("work", "download", "ACME-1", "-o", "b.txt")
	if data, _ := os.ReadFile(filepath.Join(p.dir, "b.txt")); string(data) != "one" {
		t.Errorf("b.txt = %q", data)
	}
	p.ok("work", "attach", "ACME-1", "b.txt")
	if out := p.fails("work", "download", "ACME-1"); !strings.Contains(out, "a.txt") || !strings.Contains(out, "b.txt") {
		t.Errorf("no choice offered: %s", out)
	}
}

func TestNames(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "T")
	if out := p.fails("work", "handoff", "ACME-1", "--to", "bob", "--context", "x"); !strings.Contains(out, "nobody is called") {
		t.Errorf("handoff to an unknown name: %s", out)
	}
	p.fails("identity", "name", "not a name")
	p.ok("identity", "name", "alice")
	me, _ := p.json("identity", "show")["actor_id"].(string)
	if got := p.json("identity", "show")["name"]; got != "alice" {
		t.Errorf("name = %v", got)
	}
	if out := p.ok("identity", "list"); !strings.Contains(out, "alice") || !strings.Contains(out, me) {
		t.Errorf("list: %s", out)
	}
	// The ID is what is stored and reported, whatever was typed.
	for _, ref := range []string{"Alice", "me", me} {
		if got := p.json("work", "assign", "ACME-1", ref)["actor"]; got != me {
			t.Errorf("assign %s: actor = %v", ref, got)
		}
	}
	p.ok("identity", "name", "alicia")
	p.fails("work", "unassign", "ACME-1", "alice")
	p.ok("work", "unassign", "ACME-1", "alicia")

	q := cliProject{t, t.TempDir()}
	q.fails("init", "-p", "ACME", "--name", "me")
	if _, err := os.Stat(filepath.Join(q.dir, ".dits")); err == nil {
		t.Error("a refused name left a project behind")
	}
	if out := q.ok("init", "-p", "ACME", "--name", "bob"); !strings.Contains(out, "You are bob") {
		t.Errorf("init: %s", out)
	}
}

// Agents working in one folder run commands at the same time.
func TestParallelUse(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "First")
	const agents = 12
	atOnce := func(args func(i int) []string) (succeeded int) {
		results := make(chan error, agents)
		for i := range agents {
			go func() {
				_, errOut, err := p.run(args(i)...)
				if err != nil {
					err = errors.New(errOut)
				}
				results <- err
			}()
		}
		for range agents {
			if err := <-results; err == nil {
				succeeded++
			} else if strings.Contains(err.Error(), "locked") {
				t.Error(err)
			}
		}
		return succeeded
	}

	if n := atOnce(func(i int) []string { return []string{"work", "comment", "ACME-1", "c"} }); n != agents {
		t.Errorf("%d of %d comments succeeded", n, agents)
	}
	if got := strings.Count(p.ok("work", "show", "ACME-1", "--json"), `"Body": "c"`); got != agents {
		t.Errorf("%d of %d comments are shown", got, agents)
	}
	if n := atOnce(func(i int) []string { return []string{"work", "create", "More"} }); n != agents {
		t.Errorf("%d of %d items were created", n, agents)
	}
	if out := p.ok("work", "list"); !strings.Contains(out, "ACME-13 ") {
		t.Errorf("items share or skip IDs:\n%s", out)
	}
	if n := atOnce(func(i int) []string { return []string{"work", "lease", "ACME-1"} }); n != 1 {
		t.Errorf("%d agents got the same lease", n)
	}
}

func TestAgentsInOneFolder(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "T")
	p.ok("--as", "w1", "work", "lease", "ACME-1")
	p.ok("--as", "w1", "work", "start", "ACME-1")
	for _, args := range [][]string{
		{"--as", "w2", "work", "lease", "ACME-1"}, {"--as", "w2", "work", "complete", "ACME-1", "x"}, {"work", "complete", "ACME-1", "x"},
	} {
		p.fails(args...)
	}
	if out := p.fails("--as", "w2", "work", "checkpoint", "ACME-1", "x"); !strings.Contains(out, "w1 holds the lease, and you act as w2") {
		t.Errorf("checkpoint by another: %s", out)
	}
	if out := p.ok("--as", "w2", "work", "inbox"); !strings.Contains(out, "Nothing is waiting") {
		t.Errorf("w2's inbox: %s", out)
	}
	if out := p.ok("--as", "w2", "work", "list"); !strings.Contains(out, "in progress by w1") {
		t.Errorf("list: %s", out)
	}
	if out := p.fails("--as", "w1", "work", "lease", "ACME-1"); !strings.Contains(out, "you already hold") {
		t.Errorf("lease twice: %s", out)
	}
	p.ok("--as", "w1", "work", "complete", "ACME-1", "x")
	// The owner's own name means the owner, not a second agent.
	p.ok("identity", "name", "w3")
	owner := p.json("identity", "show")
	if got := p.json("--as", "W3", "identity", "show"); got["actor_id"] != owner["actor_id"] || got["name"] != "w3" {
		t.Errorf("acting under the owner's name: %v, want %v", got, owner)
	}
}

// Agents wait while others work, so they must be told when all is finished.
func TestSaysWhenAllIsFinished(t *testing.T) {
	p := newProject(t)
	says := func(status int, want string, args ...string) {
		t.Helper()
		if out := p.exits(status, args...); !strings.Contains(out, want) {
			t.Errorf("%v: %s", args, out)
		}
	}
	says(4, "No work items yet", "work", "ready")
	says(4, "No work items yet", "work", "list")
	p.ok("work", "create", "T")
	says(0, "ACME-1", "work", "ready")
	says(4, "Nothing is ready", "work", "ready", "--kind", "issue")
	says(4, "No work items found", "work", "list", "--kind", "issue")
	p.ok("work", "lease", "ACME-1")
	says(3, "unfinished work", "work", "ready")
	says(3, "[]", "work", "ready", "--json")
	says(0, "ACME-1", "work", "list")
	says(3, "nothing is free now", "--as", "w2", "work", "lease", "--next")
	says(3, "waited 1s", "--as", "w2", "work", "lease", "--next", "--wait=1s")
	says(1, "you still hold", "work", "lease", "--next")
	p.ok("work", "start", "ACME-1")
	p.ok("work", "complete", "ACME-1", "done", "--keep-open")
	says(3, "unfinished work", "work", "ready")
	says(3, "nothing is free now", "work", "lease", "--next")
	p.ok("work", "close", "ACME-1")
	says(4, "every item is finished (1 in all)", "work", "ready")
	says(4, "every item is finished (1 in all)", "work", "list")
	says(4, "[]", "work", "ready", "--json")
	says(4, "[]", "work", "list", "--json")
	says(4, "no unfinished work", "work", "lease", "--next", "--wait")
	says(0, "ACME-1", "work", "list", "--all")
	says(0, "No work items found", "work", "list", "--status", "blocked")
}

func TestCompleteFinishesTheItem(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "First")
	p.ok("work", "create", "Second", "--depends-on", "ACME-1")
	p.ok("work", "lease", "ACME-1")
	p.ok("work", "start", "ACME-1")
	out := p.ok("work", "complete", "ACME-1", "Done")
	for _, want := range []string{"Completed and closed ACME-1", "Now ready: ACME-2"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in %s", want, out)
		}
	}
	if out := p.ok("work", "close", "ACME-1"); !strings.Contains(out, "Already closed") {
		t.Errorf("close after complete: %s", out)
	}
	if out := p.fails("work", "lease", "ACME-1"); !strings.Contains(out, "is closed") {
		t.Errorf("lease after complete: %s", out)
	}
	if out := p.ok("work", "inbox"); !strings.Contains(out, "Nothing is waiting") {
		t.Errorf("inbox: %s", out)
	}
}

// Agents opened every item before choosing one, because ready gave only titles.
func TestReadySaysEnoughToStart(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "First", "--body", "Do this\nand that", "--priority", "critical")
	p.ok("work", "comment", "ACME-1", "careful")
	p.ok("work", "create", "Second", "--depends-on", "ACME-1")
	p.ok("work", "create", "Third")
	p.ok("work", "lease", "ACME-3")
	out := p.ok("work", "ready")
	for _, want := range []string{"      Do this\n      and that\n", "More in dits work show ACME-1: 1 comment\n", "Not ready: 1 leased, 1 waiting"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	p.ok("work", "create", "Long", "--body", strings.Repeat("wörd ", 500), "--priority", "high")
	if out := p.ok("work", "ready"); len(out) > 1500 || !strings.Contains(out, "wörd …") || !strings.Contains(out, "dits work show ACME-4: the full description\n") {
		t.Errorf("long description:\n%s", out)
	}
	for range 10 {
		p.ok("work", "create", "More")
	}
	if out := p.ok("work", "ready"); !strings.Contains(out, "\n2 more ready") {
		t.Errorf("no limit:\n%s", out)
	}
	if out := p.ok("work", "ready", "-n", "0"); strings.Contains(out, "more ready") {
		t.Errorf("-n 0 left some out:\n%s", out)
	}
	var items []any
	if err := json.Unmarshal([]byte(p.ok("work", "ready", "--json")), &items); err != nil || len(items) != 12 {
		t.Errorf("json: %v, %d items", err, len(items))
	}
}

func TestLeaseNext(t *testing.T) {
	p := newProject(t)
	says := func(want string, args ...string) {
		t.Helper()
		if out := p.fails(args...); !strings.Contains(out, want) {
			t.Errorf("%v: %s", args, out)
		}
	}
	says("no unfinished work", "work", "lease", "--next")
	p.ok("work", "create", "Later", "--priority", "low")
	p.ok("work", "create", "First", "--priority", "high", "--body", strings.Repeat("Read all of this.\n", 20)+"The end")
	p.ok("work", "create", "Bug", "--kind", "issue", "--depends-on", "ACME-2")

	says("either", "work", "lease")
	says("either", "work", "lease", "ACME-1", "--next")
	says("--next only", "work", "lease", "ACME-1", "--kind", "task")
	says("of kind issue is free now: 0 leased, 1 waiting", "work", "lease", "--next", "--kind", "issue")
	out := p.ok("work", "lease", "--next")
	for _, want := range []string{"Leased ACME-2", "First", "The end", "Next: do it, then dits work complete ACME-2"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in: %s", want, out)
		}
	}
	says("you still hold the lease on ACME-2", "work", "lease", "--next")
	p.ok("work", "checkpoint", "ACME-2", "Begun")
	p.ok("work", "lease-release", "ACME-2")
	// Interrupted work goes first for whoever began it, by priority for others.
	p.ok("work", "priority", "ACME-1", "critical")
	if got := p.json("--as", "w1", "work", "lease", "--next"); got["id"] != "ACME-1" || got["item"].(map[string]any)["Title"] != "Later" {
		t.Errorf("w1 got %v", got)
	}
	if out := p.ok("work", "lease", "--next"); !strings.Contains(out, "Leased ACME-2") || !strings.Contains(out, "goes on now") {
		t.Errorf("own work: %s", out)
	}
	says("nothing is free now: 2 leased, 1 waiting", "--as", "w2", "work", "lease", "--next")
	p.ok("work", "complete", "ACME-2", "x")
	p.ok("work", "assign", "ACME-3", "w1")
	says("1 meant for others", "--as", "w2", "work", "lease", "--next")
}

func TestLeaseNextWaits(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	says := func(want string, args ...string) {
		t.Helper()
		start := time.Now()
		if out := p.fails(args...); !strings.Contains(out, want) {
			t.Errorf("%v: %s", args, out)
		}
		if d := time.Since(start); d > 8*time.Second {
			t.Errorf("%v took %s", args, d)
		}
	}
	next := []string{"work", "lease", "--next"}
	says("--wait=5m", append(next, "--wait", "5m")...)
	says("more than 0", append(next, "--wait=0s")...)
	says("with --next only", "work", "lease", "ACME-1", "--wait")
	says("no unfinished work", append(next, "--wait")...) // at once

	p.ok("work", "create", "A")
	p.ok("work", "create", "B", "--depends-on", "ACME-1")
	p.ok("--as", "w1", "work", "lease", "ACME-1")
	p.ok("--as", "w1", "work", "start", "ACME-1")
	says("you still hold", "--as", "w1", "work", "lease", "--next", "--wait") // at once
	says("add --wait", next...)
	says("waited 1s, but nothing is free now: 1 leased, 1 waiting", append(next, "--wait=1s")...)

	done := make(chan string)
	go func() {
		out, errOut, _ := p.run(append(next, "--wait")...)
		done <- errOut + out
	}()
	time.Sleep(500 * time.Millisecond)
	p.ok("--as", "w1", "work", "complete", "ACME-1", "x")
	select {
	case out := <-done:
		if !strings.Contains(out, "waiting for up to 1m40s") || !strings.Contains(out, "Leased ACME-2") {
			t.Errorf("waited: %s", out)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("it went on waiting")
	}
}

// Some kinds end otherwise than by closing: that is finished too.
func TestExitStatusOfOtherWorkflows(t *testing.T) {
	p := newProject(t)
	p.ok("work", "create", "Run it", "--kind", "execution")
	p.exits(0, "work", "ready")
	p.ok("work", "status", "ACME-1", "completed")
	p.exits(4, "work", "ready")
	p.exits(4, "work", "lease", "--next")
	if out := p.exits(4, "work", "list"); !strings.Contains(out, "ACME-1") {
		t.Errorf("list: %s", out)
	}
}

// Agents claimed an item, did the work and could not complete it, because they
// had not started an attempt.
func TestAttemptBeginsWithTheLease(t *testing.T) {
	p := newProject(t)
	for _, title := range []string{"A", "B", "C", "D"} {
		p.ok("work", "create", title)
	}
	attempts := func(id string) string {
		t.Helper()
		var all []string
		for _, a := range p.json("work", "show", id)["Attempts"].([]any) {
			all = append(all, a.(map[string]any)["Status"].(string))
		}
		return strings.Join(all, " ")
	}
	want := func(id, want string) {
		t.Helper()
		if got := attempts(id); got != want {
			t.Errorf("%s: attempts %q, want %q", id, got, want)
		}
	}

	lease := p.json("work", "lease", "ACME-1")
	want("ACME-1", "running")
	if out := p.ok("work", "start", "ACME-1"); !strings.Contains(out, "running already") { // as before
		t.Errorf("start: %s", out)
	}
	if got := p.json("work", "complete", "ACME-1", "Done"); got["attempt_id"] != lease["attempt_id"] || got["attempt_id"] == "" {
		t.Errorf("leased %v, completed %v", lease, got)
	}
	want("ACME-1", "completed")
	if out := p.fails("work", "complete", "ACME-1", "Done"); !strings.Contains(out, "is closed") {
		t.Errorf("completed twice: %s", out)
	}

	// After a failure, the next checkpoint or complete begins another one, but a
	// repeated fail does not.
	p.ok("work", "lease", "ACME-2")
	p.ok("work", "fail", "ACME-2", "broke", "--retryable")
	p.fails("work", "fail", "ACME-2", "broke", "--retryable")
	want("ACME-2", "failed")
	p.ok("work", "checkpoint", "ACME-2", "Again")
	want("ACME-2", "failed running")
	p.ok("work", "fail", "ACME-2", "broke", "--retryable")
	p.ok("work", "complete", "ACME-2", "Third time lucky")
	want("ACME-2", "failed failed completed")

	// What was leased and given back is not interrupted work.
	p.ok("work", "lease", "ACME-3")
	p.ok("work", "lease-release", "ACME-3")
	want("ACME-3", "abandoned")
	if out := p.ok("work", "inbox"); strings.Contains(out, "ACME-3") {
		t.Errorf("inbox after release: %s", out)
	}
	if out := p.ok("--as", "w1", "work", "lease", "ACME-3"); strings.Contains(out, "take over") {
		t.Errorf("lease after release: %s", out)
	}

	// Nor does closing leave an attempt running.
	p.ok("work", "lease", "ACME-4")
	p.ok("work", "checkpoint", "ACME-4", "Not needed after all")
	p.ok("work", "close", "ACME-4")
	want("ACME-4", "abandoned")
}

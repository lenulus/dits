package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/lenulus/pf/internal/pilot/mcp"
	"github.com/lenulus/pf/internal/pilot/projections"
)

// fakeClient implements only the calls these tests make.
type fakeClient struct {
	mcp.Client
	err error
}

func (f fakeClient) SetStatus(context.Context, string, string) error { return f.err }
func (f fakeClient) WorkCreate(context.Context, string, string, string) (string, error) {
	return "ACME-7", nil
}
func (f fakeClient) Link(context.Context, string, string, string) error { return f.err }

func TestMutateResponse(t *testing.T) {
	refused := errors.New("draft -> shipped not allowed")
	for _, tc := range []struct {
		name, body string
		err        error
		code       int
		want       map[string]any
	}{
		{"saved", `{"action":"updateMilestone","id":"ACME-1","patch":{"status":"ack_filed"}}`, nil, 200, map[string]any{"ok": true}},
		{"refused", `{"action":"updateMilestone","id":"ACME-1","patch":{"status":"shipped"}}`, refused, 502, map[string]any{"ok": false, "error": refused.Error()}},
		{"created", `{"action":"newMilestone","title":"T"}`, nil, 200, map[string]any{"ok": true, "id": "ACME-7"}},
		{"created but not linked", `{"action":"spawnMilestone","title":"T","rfcId":"ACME-2"}`, refused, 502, map[string]any{"ok": false, "error": refused.Error(), "id": "ACME-7"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{Client: fakeClient{err: tc.err}, Indicators: projections.NewCache()}
			w := httptest.NewRecorder()
			s.postAPIMutate(w, httptest.NewRequest(http.MethodPost, "/api/mutate", strings.NewReader(tc.body)))
			var got map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if w.Code != tc.code || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %d %v, want %d %v", w.Code, got, tc.code, tc.want)
			}
		})
	}
}

func TestBuildNextStatuses(t *testing.T) {
	var meta mcp.Meta
	if err := json.Unmarshal([]byte(`{
		"work_kinds":[{"slug":"m","workflow_slug":"w"},{"slug":"free","workflow_slug":"any"}],
		"workflows":[
			{"slug":"w","statuses":[{"slug":"draft"},{"slug":"done"},{"slug":"aborted"}],
			 "transitions":[{"from":"draft","to":"done"},{"from":"*","to":"aborted"}]},
			{"slug":"any","statuses":[{"slug":"a"}],"transitions":[]}]}`), &meta); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string][]string{"m": {"draft": {"done", "aborted"}, "done": {"aborted"}, "aborted": {}}}
	if got := buildNextStatuses(meta); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// recorder notes the writes it is asked for.
type recorder struct {
	mcp.Client
	item  mcp.WorkItem
	calls []string
	fail  string // the first word of a call to refuse
}

func (r *recorder) note(parts ...string) error {
	r.calls = append(r.calls, strings.Join(parts, " "))
	if parts[0] == r.fail {
		return errors.New("refused")
	}
	return nil
}

func (r *recorder) WorkGet(context.Context, string) (mcp.WorkItem, error) { return r.item, nil }
func (r *recorder) SetTitle(_ context.Context, id, v string) error        { return r.note("title", id, v) }
func (r *recorder) FieldSet(_ context.Context, id, f, v string) error {
	return r.note("field", id, f, v)
}
func (r *recorder) Observe(_ context.Context, id, body string, data json.RawMessage) error {
	return r.note("observe", id, body, string(data))
}
func (r *recorder) AckClear(_ context.Context, id, who string) error { return r.note("clear", id, who) }
func (r *recorder) BindRole(_ context.Context, id, role, a string) error {
	return r.note("bind", id, role, a)
}
func (r *recorder) UnbindRole(_ context.Context, id, role, a string) error {
	return r.note("unbind", id, role, a)
}
func (r *recorder) Classify(_ context.Context, id, tax, n string) error {
	return r.note("classify", id, tax, n)
}
func (r *recorder) Declassify(_ context.Context, id, tax, n string) error {
	return r.note("declassify", id, tax, n)
}

func dispatch(t *testing.T, r *recorder, body string) error {
	t.Helper()
	var req mutateReq
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	_, err := (&Server{Client: r}).dispatchMutate(context.Background(), req)
	return err
}

// Each edit the app offers must reach DITS as a write that changes something.
func TestEditsAreSent(t *testing.T) {
	item := mcp.WorkItem{
		RoleBindings:    []mcp.RoleBinding{{RoleSlug: "pilot", Actor: "ann"}},
		Classifications: []mcp.Classification{{TaxonomySlug: "org", NodeSlug: "old"}},
	}
	for _, tc := range []struct{ body, want string }{
		{`{"action":"updateMilestone","id":"A","patch":{"statusNarrative":"ok"}}`, `observe A ok {"entry_type":"status"}`},
		{`{"action":"updateMilestone","id":"A","patch":{"targetISO":"2026-09-01"}}`, "field A target_iso 2026-09-01"},
		{`{"action":"updateMilestone","id":"A","patch":{"pilot":null}}`, "unbind A pilot ann"},
		{`{"action":"updateMilestone","id":"A","patch":{"orgNode":"new"}}`, "classify A org new; declassify A org old"},
		{`{"action":"updateMilestone","id":"A","patch":{"orgNode":null}}`, "declassify A org old"},
		{`{"action":"updateRfc","id":"A","patch":{"acceptance":"x"}}`, "field A acceptance_criteria x"},
		{`{"action":"updateDecision","id":"A","patch":{"owner":"bob"}}`, "field A owner bob"},
		{`{"action":"updateDecision","id":"A","patch":{"summary":"why"}}`, "title A why"},
		{`{"action":"updateOutcome","id":"A","patch":{"by":"bob"}}`, "field A evaluator bob"},
		{`{"action":"setAck","id":"A","who":"builder","ackAct":"pending"}`, "clear A builder"},
	} {
		r := &recorder{item: item}
		if err := dispatch(t, r, tc.body); err != nil {
			t.Errorf("%s: %v", tc.body, err)
		} else if got := strings.Join(r.calls, "; "); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.body, got, tc.want)
		}
	}
	for _, body := range []string{
		`{"action":"nonsense"}`,
		`{"action":"updateMilestone","id":"A","patch":{"nonsense":1}}`,
		`{"action":"updateMilestone","id":"A","patch":{"statusNarrative":""}}`,
		`{"action":"updateDecision","id":"A","patch":{"nonsense":1}}`,
		`{"action":"updateOutcome","id":"A","patch":{"nonsense":1}}`,
		`{"action":"setAck","id":"A","who":"builder","ackAct":"nonsense"}`,
	} {
		if err := dispatch(t, &recorder{}, body); err == nil {
			t.Errorf("%s: reported as saved", body)
		}
	}
}

func TestMoveBinding(t *testing.T) {
	item := mcp.WorkItem{RoleBindings: []mcp.RoleBinding{{RoleSlug: "pilot", Actor: "ann"}}}
	const move = `{"action":"updateBinding","id":"B","role":"reviewer","actor":"ann","fromId":"A","fromRole":"pilot"}`
	for fail, want := range map[string]string{
		"":     "bind B reviewer ann; unbind A pilot ann",
		"bind": "bind B reviewer ann", // the old binding stays
	} {
		r := &recorder{item: item, fail: fail}
		if err := dispatch(t, r, move); (err != nil) != (fail != "") {
			t.Errorf("fail=%q: err = %v", fail, err)
		}
		if got := strings.Join(r.calls, "; "); got != want {
			t.Errorf("fail=%q: got %s, want %s", fail, got, want)
		}
	}
}

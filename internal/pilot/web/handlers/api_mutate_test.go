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

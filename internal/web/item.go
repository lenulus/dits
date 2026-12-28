package web

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lenulus/dits/internal/domain"
)

type itemData struct {
	ref
	State    state
	Body     string
	Kind     string
	Priority string
	Created  time.Time
	By       string
	Labels   []string
	Assigned []string
	Working  *task
	Needs    []need
	Related  []relation
	Files    []file
	Findings []finding
	History  []entry // the latest first
}

type relation struct {
	What string
	To   ref
	Note string
}

type file struct {
	Name, URL, What, Size, By string
	Added                     time.Time
}

type finding struct {
	Text       string
	Confidence int // percent
	Retracted  bool
	Evidence   []string
}

func (p *Pages) item(w http.ResponseWriter, r *http.Request) {
	pr, wi, ok := p.find(w, r)
	if !ok {
		return
	}
	events, err := p.db.GetEventsForWorkItem(r.Context(), wi.ID)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	d := itemData{
		ref: refTo(wi), State: pr.state(wi), Body: strings.TrimSpace(wi.Body), Kind: wi.Kind, Priority: wi.Priority,
		Created: wi.CreatedAt, By: pr.name(wi.CreatedBy), Labels: wi.Labels, Needs: pr.needsOf(wi),
	}
	if wi.LeaseHolder != nil && !pr.q.IsDone(wi) {
		t := pr.task(wi)
		d.Working = &t
	}
	for _, a := range wi.Assignees {
		d.Assigned = append(d.Assigned, pr.name(a))
	}
	for _, rel := range pr.q.Relations(wi.ID) {
		to := relation{What: words(rel.Type), To: ref{ID: string(rel.TargetWorkItem)}}
		if other := pr.q.Item(rel.TargetWorkItem); other != nil {
			to.To, to.Note = refTo(other), other.Status
		}
		d.Related = append(d.Related, to)
	}
	for _, a := range wi.Artifacts {
		d.Files = append(d.Files, file{
			Name: a.Filename, URL: d.URL + "/files/" + url.PathEscape(string(a.ID)), Size: size(a.SizeBytes),
			What: words(strings.Trim(a.ArtifactType+", "+a.SemanticRole, ", ")), By: pr.name(a.AddedBy), Added: a.AddedAt,
		})
	}
	for _, f := range wi.Findings {
		out := finding{Text: f.Statement, Confidence: int(f.Confidence*100 + .5), Retracted: f.Retracted}
		for _, e := range f.EvidenceRefs {
			out.Evidence = append(out.Evidence, fileName(wi, e))
		}
		d.Findings = append(d.Findings, out)
	}
	for _, evt := range slices.Backward(domain.CausalOrder(events)) {
		d.History = append(d.History, pr.tell(wi, evt))
	}
	p.render(w, r, "item", pr, d.ID+" "+wi.Title, d)
}

// find returns the item that a request names, by its short or internal ID.
func (p *Pages) find(w http.ResponseWriter, r *http.Request) (*project, *domain.WorkItem, bool) {
	pr, err := p.load(r.Context())
	if err != nil {
		p.fail(w, r, err)
		return nil, nil, false
	}
	id := chi.URLParam(r, "id")
	if plain, err := url.PathUnescape(id); err == nil {
		id = plain
	}
	items := pr.q.Items()
	for i := range items {
		if strings.EqualFold(string(items[i].SharedID), id) || string(items[i].ID) == id {
			return pr, &items[i], true
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	p.render(w, r, "missing", pr, "Not found", id)
	return nil, nil, false
}

// file sends an attached file. Text and pictures open in the browser, anything
// else is saved: a page made by an agent must not run as one of ours.
func (p *Pages) file(w http.ResponseWriter, r *http.Request) {
	_, wi, ok := p.find(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "file")
	for _, a := range wi.Artifacts {
		if string(a.ID) != id {
			continue
		}
		content, err := p.blobs.Get(r.Context(), a.ContentHash)
		if err != nil {
			http.Error(w, "This file has not reached the server yet.", http.StatusNotFound)
			return
		}
		defer content.Close()
		kind, how := safeType(a.MimeType)
		w.Header().Set("Content-Type", kind)
		w.Header().Set("Content-Disposition", mime.FormatMediaType(how, map[string]string{"filename": a.Filename}))
		if _, err := io.Copy(w, content); err != nil {
			p.logger.DebugContext(r.Context(), "file not sent whole", slog.Any("err", err))
		}
		return
	}
	http.Error(w, "This item has no such file.", http.StatusNotFound)
}

func safeType(given string) (kind, how string) {
	kind, _, _ = mime.ParseMediaType(given)
	switch {
	case slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp"}, kind):
		return kind, "inline"
	case strings.HasPrefix(kind, "text/"), kind == "application/json":
		return "text/plain; charset=utf-8", "inline"
	}
	return "application/octet-stream", "attachment"
}

func fileName(wi *domain.WorkItem, hash string) string {
	for _, a := range wi.Artifacts {
		if a.ContentHash == hash || string(a.ID) == hash {
			return a.Filename
		}
	}
	return hash
}

// entry is one thing that happened to an item.
type entry struct {
	Who   string
	When  time.Time
	What  string
	Text  string
	Tone  string // as for state
	Minor bool   // bookkeeping, not news
	With  string // the tool or model that made it
}

// tell says what an event was, for people.
func (pr *project) tell(wi *domain.WorkItem, evt domain.Event) entry {
	e := entry{Who: pr.name(evt.ActorID), When: evt.Timestamp}
	var by struct {
		ProducedBy *domain.ProducedBy `json:"produced_by"`
	}
	if json.Unmarshal(evt.Payload, &by) == nil && by.ProducedBy != nil {
		e.With = strings.Trim(by.ProducedBy.Model+", "+by.ProducedBy.Tool, ", ")
	}
	told, err := pr.wording(wi, evt, &e)
	if err != nil || !told {
		// A newer client can send what this server has no words for.
		e.What, e.Text = words(strings.TrimPrefix(string(evt.Type), "work.")), string(evt.Payload)
	}
	return e
}

// wording fills in what an event was, and reports whether it knows its type.
func (pr *project) wording(wi *domain.WorkItem, evt domain.Event, e *entry) (bool, error) {
	var bad error
	read := func(into any) {
		if len(evt.Payload) > 0 {
			bad = errors.Join(bad, json.Unmarshal(evt.Payload, into))
		}
	}
	say := func(tone, what, text string) { e.Tone, e.What, e.Text = tone, what, text }
	minor := func(what string) { e.What, e.Minor = what, true }
	other := func(id domain.WorkItemID) string {
		if o := pr.q.Item(id); o != nil {
			return refTo(o).ID + " " + o.Title
		}
		return string(id)
	}
	percent := func(p float64) string {
		if p <= 0 {
			return ""
		}
		return " (" + itoa(int(p*100+.5)) + "%)"
	}

	switch evt.Type {
	case domain.EventWorkCreated:
		say("", "created this", "")
	case domain.EventWorkTitleSet:
		var p domain.TitleSetPayload
		read(&p)
		say("", "changed the title", p.Title)
	case domain.EventWorkBodySet:
		var p domain.BodySetPayload
		read(&p)
		say("", "changed the description", p.Body)
	case domain.EventWorkStatusSet:
		var p domain.StatusSetPayload
		read(&p)
		say("", "set the status to "+words(p.To), "")
	case domain.EventWorkPrioritySet:
		var p domain.PrioritySetPayload
		read(&p)
		minor("set the priority to " + p.Priority)
	case domain.EventWorkLabelAdded:
		var p domain.LabelPayload
		read(&p)
		minor("added the label " + p.LabelSlug)
	case domain.EventWorkLabelRemoved:
		var p domain.LabelPayload
		read(&p)
		minor("removed the label " + p.LabelSlug)
	case domain.EventWorkAssigned:
		var p domain.AssignPayload
		read(&p)
		say("", "assigned this to "+pr.name(p.Assignee), "")
	case domain.EventWorkUnassigned:
		var p domain.AssignPayload
		read(&p)
		say("", "took this off "+pr.name(p.Assignee), "")
	case domain.EventWorkCommented:
		var p domain.CommentPayload
		read(&p)
		say("", "commented", p.Body)
	case domain.EventWorkClosed:
		var p domain.ClosedPayload
		read(&p)
		say("ok", "closed this", p.Reason)
	case domain.EventWorkReopened:
		say("stop", "reopened this", "")

	case domain.EventWorkLeased:
		var p domain.LeasedPayload
		read(&p)
		minor("leased this for " + span(time.Duration(p.LeaseDurationSec)*time.Second))
	case domain.EventWorkLeaseReleased:
		var p domain.LeaseReleasedPayload
		read(&p)
		minor("gave up the lease")
		e.Text = p.Reason
	case domain.EventWorkLeaseRenewed:
		minor("renewed the lease")
	case domain.EventWorkExecutionStarted:
		say("busy", "started work", "")
	case domain.EventWorkExecutionCompleted:
		var p domain.ExecutionCompletedPayload
		read(&p)
		say("ok", "finished the work", p.Summary)
	case domain.EventWorkExecutionFailed:
		var p domain.ExecutionFailedPayload
		read(&p)
		what := "failed, for good"
		if p.Retryable {
			what = "failed; it can be tried again"
		}
		say("stop", what, p.Error)
	case domain.EventWorkExecutionAbandoned:
		var p domain.ExecutionAbandonedPayload
		read(&p)
		say("stop", "ended an attempt that was left unfinished", p.Reason)

	case domain.EventWorkCheckpointed:
		var p domain.CheckpointedPayload
		read(&p)
		say("busy", "reported progress"+percent(p.Progress), p.Summary)
		if p.NextStep != "" {
			e.Text += "\nNext: " + p.NextStep
		}
	case domain.EventWorkProgressReported:
		var p domain.ProgressReportedPayload
		read(&p)
		say("busy", "reported progress"+percent(p.Progress), p.Message)
	case domain.EventWorkBlocked:
		var p domain.BlockedPayload
		read(&p)
		say("stop", "marked this as blocked", p.Reason)
	case domain.EventWorkUnblocked:
		var p domain.UnblockedPayload
		read(&p)
		say("ok", "unblocked this", p.Reason)

	case domain.EventWorkObservationRecorded:
		var p domain.ObservationRecordedPayload
		read(&p)
		say("", "noticed", p.Summary)
	case domain.EventWorkEvidenceAttached, domain.EventWorkArtifactAdded:
		var p domain.ArtifactAddedPayload
		read(&p)
		say("", "attached "+p.Filename, "")
	case domain.EventWorkArtifactRemoved:
		say("", "removed a file", "")
	case domain.EventWorkFindingRecorded:
		var p domain.FindingRecordedPayload
		read(&p)
		say("", "concluded"+percent(p.Confidence), p.Statement)
	case domain.EventWorkFindingRetracted:
		var p domain.FindingRetractedPayload
		read(&p)
		text := p.Reason
		for _, f := range wi.Findings {
			if f.EventID == p.OriginalEventID {
				text = f.Statement + "\nBecause: " + p.Reason
			}
		}
		say("stop", "took back a conclusion", text)

	case domain.EventWorkPlanProposed:
		var p domain.PlanProposedPayload
		read(&p)
		text := p.Summary
		if p.Plan != "" && p.Plan != p.Summary {
			text = strings.TrimSpace(text + "\n\n" + p.Plan)
		}
		say("", "proposed a plan", text)
	case domain.EventWorkPlanAccepted:
		var p domain.PlanAcceptedPayload
		read(&p)
		say("ok", "accepted the plan", p.Comment)
	case domain.EventWorkPlanRejected:
		var p domain.PlanRejectedPayload
		read(&p)
		say("stop", "rejected the plan", p.Reason)
	case domain.EventWorkStepAdded:
		var p domain.StepAddedPayload
		read(&p)
		say("", "added a step", p.Description)
	case domain.EventWorkDecisionRecorded:
		var p domain.DecisionRecordedPayload
		read(&p)
		text := p.Decision
		if p.Rationale != "" {
			text += "\nBecause: " + p.Rationale
		}
		if len(p.Alternatives) > 0 {
			text += "\nInstead of: " + strings.Join(p.Alternatives, "; ")
		}
		say("", "decided", text)

	case domain.EventWorkReviewRequested:
		var p domain.ReviewRequestedPayload
		read(&p)
		what := "asked for a review"
		if p.Reviewer != "" {
			what += " by " + pr.name(p.Reviewer)
		}
		say("stop", what, p.Scope)
	case domain.EventWorkReviewCompleted:
		var p domain.ReviewCompletedPayload
		read(&p)
		switch p.Verdict {
		case domain.VerdictApprove:
			say("ok", "reviewed this: approved", p.Comment)
		default:
			say("stop", "reviewed this: "+words(p.Verdict), p.Comment)
		}
	case domain.EventWorkHandedOff:
		var p domain.HandedOffPayload
		read(&p)
		say("stop", "offered this to "+pr.name(p.To), p.Context)
	case domain.EventWorkHandoffAccepted:
		var p domain.HandoffAcceptedPayload
		read(&p)
		say("ok", "took this over", p.Comment)
	case domain.EventWorkHandoffRejected:
		var p domain.HandoffRejectedPayload
		read(&p)
		say("stop", "declined to take this over", p.Reason)

	case domain.EventWorkEvalRequested:
		var p domain.EvalRequestedPayload
		read(&p)
		say("stop", "asked for an eval", p.Scope)
	case domain.EventWorkEvalCompleted:
		var p domain.EvalCompletedPayload
		read(&p)
		tone := "stop"
		if p.Verdict == "pass" {
			tone = "ok"
		}
		say(tone, "evaluated this: "+words(p.Verdict), strings.TrimSpace(p.Summary+"\n"+string(p.Metrics)))
	case domain.EventWorkOutcomeRetained:
		var p domain.OutcomeRetainedPayload
		read(&p)
		say("ok", "kept "+p.SubjectKind+" "+fileName(wi, p.SubjectRef), p.Reason)
	case domain.EventWorkOutcomeDiscarded:
		var p domain.OutcomeDiscardedPayload
		read(&p)
		say("", "discarded "+p.SubjectKind+" "+fileName(wi, p.SubjectRef), p.Reason)

	case domain.EventWorkLinked:
		var p domain.RelationPayload
		read(&p)
		minor("noted that this " + words(p.RelationType) + " " + other(p.TargetWorkItem))
	case domain.EventWorkUnlinked:
		var p domain.RelationPayload
		read(&p)
		minor("noted that this no longer " + words(p.RelationType) + " " + other(p.TargetWorkItem))
	default:
		return false, nil
	}
	return true, bad
}

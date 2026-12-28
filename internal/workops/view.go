package workops

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/lenulus/dits/internal/domain"
)

// ItemView encodes a work item for a person's or an agent's tools to read. It
// leaves out empty fields, which otherwise make up most of the output, and adds
// what the item alone does not say: whether it is ready, which items it waits
// for, and its relations from both sides, by short ID and title.
type ItemView struct {
	Item  domain.WorkItem
	Queue *domain.Queue
}

func (v ItemView) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	add := func(name string, value any) error {
		data, err := EncodeJSON(value)
		if err == nil {
			if b.Len() > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, "%q:%s", name, data)
		}
		return err
	}
	item := reflect.ValueOf(v.Item)
	for i := 0; i < item.NumField(); i++ {
		f := item.Field(i)
		if !item.Type().Field(i).IsExported() {
			continue
		}
		switch f.Kind() { // booleans and numbers are always kept
		case reflect.Slice, reflect.Map, reflect.String:
			if f.Len() == 0 {
				continue
			}
		case reflect.Pointer:
			if f.IsNil() {
				continue
			}
		}
		if err := add(item.Type().Field(i).Name, f.Interface()); err != nil {
			return nil, err
		}
	}
	if err := add("Ready", v.Queue.IsReady(&v.Item)); err != nil {
		return nil, err
	}
	var waits []string
	for _, on := range v.Queue.WaitingFor(v.Item.ID) {
		waits = append(waits, DisplayID(on))
	}
	if len(waits) > 0 {
		if err := add("WaitsFor", waits); err != nil {
			return nil, err
		}
	}
	if related := RelationLines(v.Queue, &v.Item); len(related) > 0 {
		if err := add("RelatedItems", related); err != nil {
			return nil, err
		}
	}
	return []byte("{" + b.String() + "}"), nil
}

// ItemViews wraps several items.
func ItemViews(q *domain.Queue, items []domain.WorkItem) []ItemView {
	out := make([]ItemView, len(items))
	for i := range items {
		out[i] = ItemView{items[i], q}
	}
	return out
}

// EncodeJSON is json.Marshal without the escaping of <, > and &, which is only
// needed inside HTML.
func EncodeJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return bytes.TrimSpace(b.Bytes()), err
}

// DisplayID is an item's short ID, or its internal one if it has none yet.
func DisplayID(wi *domain.WorkItem) string {
	if wi.SharedID != "" {
		return string(wi.SharedID)
	}
	return string(wi.ID)
}

// ItemRef names an item so that its ID need not be looked up.
func ItemRef(wi *domain.WorkItem) string {
	return fmt.Sprintf("%s %q (%s)", DisplayID(wi), wi.Title, wi.Status)
}

// RelationLines lists an item's relations, those recorded on the other item
// included.
func RelationLines(q *domain.Queue, wi *domain.WorkItem) []string {
	var lines []string
	for _, r := range q.Relations(wi.ID) {
		target := string(r.TargetWorkItem)
		if other := q.Item(r.TargetWorkItem); other != nil {
			target = ItemRef(other)
		}
		lines = append(lines, r.Type+" "+target)
	}
	return lines
}

// StateNote says why an unfinished item cannot be picked up or, if it can,
// what to know before starting it.
func StateNote(q *domain.Queue, wi *domain.WorkItem, who *domain.People) string {
	waiting := q.WaitingFor(wi.ID)
	switch {
	case q.IsDone(wi):
		return ""
	case wi.LeaseHolder != nil:
		what := "leased by"
		if wi.CurrentAttempt != nil {
			what = "in progress by"
		}
		return fmt.Sprintf("%s %s until %s", what, who.Show(*wi.LeaseHolder), wi.LeaseExpiresAt.Format(time.TimeOnly))
	case wi.Blocked:
		return "blocked: " + wi.BlockedReason
	case wi.CompletedAttempt != nil:
		return "completed, not closed"
	case wi.FailedAttempt != nil:
		return "failed; reopen it to try again"
	case len(waiting) > 0:
		ids := make([]string, len(waiting))
		for i, on := range waiting {
			ids[i] = DisplayID(on)
		}
		return "waits for " + strings.Join(ids, ", ")
	}
	var notes []string
	if a := wi.Interrupted(); a != nil {
		notes = append(notes, "started by "+who.Show(a.ActorID)+", then interrupted")
	}
	switch n := len(q.HoldsUp(wi.ID)); {
	case n == 1:
		notes = append(notes, "1 other item waits for this")
	case n > 1:
		notes = append(notes, fmt.Sprintf("%d other items wait for this", n))
	}
	return strings.Join(notes, "; ")
}

// ItemRow is an item in a list: enough to choose one by. With everything about
// each item, a list soon fills an agent's memory.
type ItemRow struct {
	SharedID  domain.SharedID   `json:",omitempty"`
	ID        domain.WorkItemID `json:",omitempty"` // only if there is no short one yet
	Title     string
	Kind      string
	Status    string
	Priority  string   `json:",omitempty"`
	Labels    []string `json:",omitempty"`
	Assignees []string `json:",omitempty"`
	Ready     bool
	// Note says who has the item, what it waits for, or what to know before
	// starting it.
	Note string `json:",omitempty"`
}

func ItemRows(q *domain.Queue, items []domain.WorkItem, who *domain.People) []ItemRow {
	rows := make([]ItemRow, len(items))
	for i := range items {
		wi := &items[i]
		rows[i] = ItemRow{SharedID: wi.SharedID, Title: wi.Title, Kind: wi.Kind, Status: wi.Status, Priority: wi.Priority,
			Labels: wi.Labels, Ready: q.IsReady(wi), Note: StateNote(q, wi, who)}
		if wi.SharedID == "" {
			rows[i].ID = wi.ID
		}
		for _, a := range wi.Assignees {
			rows[i].Assignees = append(rows[i].Assignees, who.Show(a))
		}
	}
	return rows
}

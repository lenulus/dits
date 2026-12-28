package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/lenulus/pf/internal/domain"
	"github.com/spf13/cobra"
)

func jsonOutput(cmd *cobra.Command) bool {
	v, _ := cmd.Flags().GetBool("json")
	return v
}

func printJSON(v any) error {
	data, err := encodeJSON(v)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, data, "", "  "); err != nil {
		return err
	}
	fmt.Println(out.String())
	return nil
}

// encodeJSON is json.Marshal without the escaping of <, > and &, which is
// only needed inside HTML.
func encodeJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return bytes.TrimSpace(b.Bytes()), err
}

// itemJSON encodes a work item without its empty fields, which otherwise make
// up most of the output. Booleans and numbers are always kept.
type itemJSON domain.WorkItem

func (it itemJSON) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	v := reflect.ValueOf(it)
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		if !v.Type().Field(i).IsExported() {
			continue
		}
		switch f.Kind() {
		case reflect.Slice, reflect.Map, reflect.String:
			if f.Len() == 0 {
				continue
			}
		case reflect.Pointer:
			if f.IsNil() {
				continue
			}
		}
		data, err := encodeJSON(f.Interface())
		if err != nil {
			return nil, err
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%q:%s", v.Type().Field(i).Name, data)
	}
	return []byte("{" + b.String() + "}"), nil
}

func printItemsJSON(q *domain.Queue, items []domain.WorkItem) error {
	out := make([]json.RawMessage, len(items))
	for i := range items {
		data, err := encodeItem(q, items[i])
		if err != nil {
			return err
		}
		out[i] = data
	}
	return printJSON(out)
}

func printItemJSON(q *domain.Queue, wi domain.WorkItem) error {
	data, err := encodeItem(q, wi)
	if err != nil {
		return err
	}
	return printJSON(json.RawMessage(data))
}

// encodeItem adds what the item alone does not say: whether it is ready, and
// the short IDs of the items it is waiting for.
func encodeItem(q *domain.Queue, wi domain.WorkItem) ([]byte, error) {
	data, err := encodeJSON(itemJSON(wi))
	if err != nil {
		return nil, err
	}
	extra := struct {
		Ready     bool
		WaitsFor  []string `json:",omitempty"`
		Relations []string `json:"RelatedItems,omitempty"`
	}{q.IsReady(&wi), nil, relationLines(q, &wi)}
	for _, on := range q.WaitingFor(wi.ID) {
		extra.WaitsFor = append(extra.WaitsFor, workItemDisplayID(on))
	}
	more, err := encodeJSON(extra)
	if err != nil {
		return nil, err
	}
	return append(append(data[:len(data)-1], ','), more[1:]...), nil
}

// report prints the result of a change to an item: a sentence or, with --json,
// an object with the item's ID and the given fields, such as IDs that later
// commands need.
func report(cmd *cobra.Command, wi *domain.WorkItem, fields map[string]any, format string, args ...any) error {
	if !jsonOutput(cmd) {
		fmt.Printf(format, args...)
		return nil
	}
	out := map[string]any{"id": workItemDisplayID(wi)}
	for k, v := range fields {
		out[k] = v
	}
	return printJSON(out)
}

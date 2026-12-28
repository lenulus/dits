package sync

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

// ErrListenUnsupported means that the server is too old to tell of changes.
var ErrListenUnsupported = errors.New("the server cannot tell of changes")

// silence is how long a server that tells of changes can be silent before it
// must be gone. It sends a sign of life every 25 seconds.
const silence = time.Minute

// Listen calls changed each time that the server says something may have
// changed, the first time at once. It returns when ctx ends or the connection
// does, with an error in either case.
func (c *Client) Listen(ctx context.Context, changed func()) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	alive := time.AfterFunc(silence, func() { cancel(errors.New("the server went silent")) })
	defer alive.Stop()

	endless := *c
	endless.httpClient = &http.Client{Transport: transport} // without a limit on the whole
	body, err := endless.Do(ctx, http.MethodGet, "/api/v2/changes", "", nil)
	var status *StatusError
	if errors.As(err, &status) && (status.Code == http.StatusNotFound || status.Code == http.StatusMethodNotAllowed) {
		return ErrListenUnsupported
	}
	if err != nil {
		return err
	}
	defer body.Close()

	lines := bufio.NewScanner(body)
	for lines.Scan() {
		alive.Reset(silence)
		if strings.HasPrefix(lines.Text(), "data:") {
			changed()
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return errors.Join(errors.New("the server ended the connection"), lines.Err())
}

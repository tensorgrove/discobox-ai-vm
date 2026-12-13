package vercel

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// errNoKey names the fix, since Check is where a user meets it first.
var errNoKey = fmt.Errorf("vercel: no key: set %s to a Vercel access token that reaches the team", APIKeyEnv)

// api is Vercel's REST API (https://openapi.vercel.sh, read Dec 13, 2026),
// its sandboxes' part: one host, one key, for a sandbox and for what runs in
// it. Every call names the team.
type api struct {
	base    string
	team    string
	project string
	keys    machine.KeySource
	http    *http.Client
}

func newAPI(cfg Config, keys machine.KeySource, transport *http.Transport) *api {
	base := defaultBaseURL
	if cfg.BaseURL != "" {
		base = strings.TrimRight(cfg.BaseURL, "/")
	}
	// HTTP/1.1 alone: over HTTP/2 every command's output stream would share
	// one connection, and one its reader has not drained would hold up every
	// other call (seen on Daytona, Dec 5, 2026).
	if transport != nil {
		transport = transport.Clone()
		transport.ForceAttemptHTTP2 = false
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		if transport.TLSClientConfig != nil {
			transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
	}
	// No client-wide Timeout: it would cut a command's output stream off. A
	// JSON call is bounded by callTimeout instead, and a stream by its
	// caller.
	return &api{base: base, team: cfg.TeamID, project: cfg.ProjectID, keys: keys, http: &http.Client{Transport: transport, CheckRedirect: refuseRedirect}}
}

// refuseRedirect follows no redirect: every call carries the key, and the
// definition declares where it goes.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("vercel: refused a redirect to %s://%s%s: the driver follows none, so its key goes nowhere else", req.URL.Scheme, req.URL.Host, req.URL.Path)
}

// callTimeout bounds each JSON call, answer included. A create answers in
// about 1.5 s and a stop, once the disk is kept, in about 3.5 s (Dec 13,
// 2026); a stop of a disk of many gigabytes takes longer.
const callTimeout = 5 * time.Minute

// An answer may never come, though Vercel did what was asked: one call in
// the first full run was held until callTimeout (Dec 13, 2026). So a call
// that is safe twice is given up sooner, and asked again. Reads answer in
// well under a second, a resume in about 2 s, a delete in about 1 s, and a
// stdin write within Vercel's 30 s.
var (
	// readLimit bounds each try of a read, and readTries is how many it
	// has.
	readLimit = 20 * time.Second
	// againLimit bounds each try of a call its caller makes again: a
	// resume, a delete, a stdin write.
	againLimit = time.Minute
)

const readTries = 3

// apiError is an error Vercel answered with: its HTTP status, and the code
// and message of its body.
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("vercel: %s (%s, %d)", e.Message, e.Code, e.Status)
	}
	return fmt.Sprintf("vercel: %s (%d)", e.Message, e.Status)
}

func statusOf(err error) (int, string) {
	if ae, ok := errors.AsType[*apiError](err); ok {
		return ae.Status, ae.Code
	}
	return 0, ""
}

func isNotFound(err error) bool { s, _ := statusOf(err); return s == http.StatusNotFound }

// isStopped is a call on a session that has ended: 410 sandbox_stopped.
func isStopped(err error) bool { s, _ := statusOf(err); return s == http.StatusGone }

// isTaken is a create refused because the project has a sandbox of the
// name. Vercel answers it 400 bad_request, the code of any bad request, so
// its words tell it (Dec 13, 2026).
func isTaken(err error) bool {
	ae, ok := errors.AsType[*apiError](err)
	return ok && (ae.Status == http.StatusConflict || ae.Status == http.StatusBadRequest && strings.Contains(ae.Message, "already exists"))
}

// mayHaveHappened is a call that failed without Vercel refusing it: one
// that never answered, or that failed on Vercel's side.
func mayHaveHappened(err error) bool {
	status, _ := statusOf(err)
	return status == 0 && !errors.Is(err, errNoKey) || status >= 500
}

// unavailable reports an HTTP status that says Vercel, or its gateway,
// could not serve the request for now: machine.ErrUnavailable.
func unavailable(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// key is the key keys answers now.
func (a *api) key(ctx context.Context) (string, error) {
	if a.keys == nil {
		return "", errNoKey
	}
	key, err := a.keys(ctx)
	if err != nil {
		return "", err
	}
	if key.Secret == "" {
		return "", errNoKey
	}
	return key.Secret, nil
}

// call is one JSON call: in sent as its body (none when nil), the answer
// decoded into out (skipped when nil). A read that is not answered in time
// is asked again.
func (a *api) call(ctx context.Context, method, path string, query url.Values, in, out any) error {
	if method != http.MethodGet {
		return a.callWithin(ctx, callTimeout, method, path, query, in, out)
	}
	for try := 1; ; try++ {
		err := a.callWithin(ctx, readLimit, method, path, query, in, out)
		if try == readTries || ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
}

// callWithin is one try of a call, given up after limit.
func (a *api) callWithin(ctx context.Context, limit time.Duration, method, path string, query url.Values, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	resp, err := a.send(ctx, method, path, query, "application/json", in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decodeBody(resp, out)
}

// send makes one request. An answer of 300 or over is an error: a 401 or
// 403 is machine.ErrUnauthorized, and a 502, 503 or 504
// machine.ErrUnavailable.
func (a *api) send(ctx context.Context, method, path string, query url.Values, accept string, in any) (resp *http.Response, err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "vercel %s %s", method, path) }()
	key, err := a.key(ctx)
	if err != nil {
		return nil, err
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	q := url.Values{"teamId": {a.team}}
	maps.Copy(q, query)
	req, err := http.NewRequestWithContext(ctx, method, a.base+path+"?"+q.Encode(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", accept)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err = a.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vercel: %s %s: %w", method, path, err)
	}
	if resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return nil, statusError(errorOf(resp.StatusCode, raw, resp.Status))
}

// errorOf reads Vercel's error body, {"error": {"code", "message"}}, or else
// takes the body, or else the status, as the message.
func errorOf(status int, raw []byte, statusText string) *apiError {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	ae := &apiError{Status: status}
	if json.Unmarshal(raw, &body) == nil {
		ae.Code, ae.Message = body.Error.Code, body.Error.Message
	}
	if ae.Message == "" {
		ae.Message = strings.TrimSpace(string(raw))
	}
	if ae.Message == "" {
		ae.Message = statusText
	}
	return ae
}

// statusError is the error an answer of 300 or over is.
func statusError(ae *apiError) error {
	switch {
	case ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden:
		return fmt.Errorf("%w: %w", machine.ErrUnauthorized, ae)
	case unavailable(ae.Status):
		return fmt.Errorf("%w: %w", machine.ErrUnavailable, ae)
	}
	return ae
}

// maxBody is the most of an answer decodeBody reads.
const maxBody = 16 << 20

func decodeBody(resp *http.Response, out any) error {
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return err
	}
	if len(raw) > maxBody {
		return fmt.Errorf("vercel: %s %s answered more than %d MiB", resp.Request.Method, resp.Request.URL.Path, maxBody>>20)
	}
	return json.Unmarshal(raw, out)
}

// Sandbox and session statuses the driver reads.
const (
	statusPending  = "pending"
	statusRunning  = "running"
	statusStopping = "stopping"
	statusStopped  = "stopped"
	// A session's alone: failed ended wrong, aborted was cut, and
	// snapshotting is keeping its disk.
	statusFailed       = "failed"
	statusAborted      = "aborted"
	statusSnapshotting = "snapshotting"
)

// sandbox is a named sandbox as Vercel reports it, with the fields the
// driver reads.
type sandbox struct {
	Name             string            `json:"name"`
	Status           string            `json:"status"`
	CurrentSessionID string            `json:"currentSessionId"`
	SnapshotID       string            `json:"currentSnapshotId"`
	VCPUs            int               `json:"vcpus"`
	MemoryMiB        uint64            `json:"memory"`
	TimeoutMS        int64             `json:"timeout"`
	Network          *networkPolicy    `json:"networkPolicy"`
	Tags             map[string]string `json:"tags"`
	CreatedMS        int64             `json:"createdAt"`
}

func (sb sandbox) created() time.Time { return time.UnixMilli(sb.CreatedMS).UTC() }

// session is one run of a sandbox, from a start to its stop.
type session struct {
	ID         string         `json:"id"`
	Status     string         `json:"status"`
	StopReason string         `json:"stopReason"`
	Network    *networkPolicy `json:"networkPolicy"`
}

// ended is a session that runs no more and whose disk, if it was kept, is.
func (s session) ended() bool {
	return s.Status == statusStopped || s.Status == statusFailed || s.Status == statusAborted
}

// route is a URL of a port of the sandbox's.
type route struct {
	URL  string `json:"url"`
	Port uint32 `json:"port"`
}

// view is what a create, a read and a resume answer.
type view struct {
	Sandbox sandbox `json:"sandbox"`
	Session session `json:"session"`
	Routes  []route `json:"routes"`
	// Resumed is a read's that started the sandbox.
	Resumed bool `json:"resumed"`
}

// networkPolicy is a sandbox's firewall: mode allow-all, deny-all, or
// custom, what is listed alone.
type networkPolicy struct {
	Mode           string   `json:"mode"`
	AllowedDomains []string `json:"allowedDomains,omitempty"`
	AllowedCIDRs   []string `json:"allowedCIDRs,omitempty"`
	DeniedCIDRs    []string `json:"deniedCIDRs,omitempty"`
}

type resources struct {
	VCPUs     int    `json:"vcpus"`
	MemoryMiB uint64 `json:"memory"`
}

type source struct {
	Type       string `json:"type"`
	SnapshotID string `json:"snapshotId"`
}

type keepLast struct {
	Count         int  `json:"count"`
	DeleteEvicted bool `json:"deleteEvicted"`
}

// createSandbox is the body of POST /v4/sandboxes. Every setting that
// decides whether a VM's disk outlives a stop is sent: Vercel's default
// deletes a snapshot after 7 days.
type createSandbox struct {
	ProjectID string     `json:"projectId"`
	Name      string     `json:"name"`
	Region    string     `json:"region"`
	Image     string     `json:"image,omitempty"`
	Source    *source    `json:"source,omitempty"`
	Resources *resources `json:"resources,omitempty"`
	TimeoutMS int64      `json:"timeout"`
	// Ports have a public URL each. Always sent: none is [].
	Ports []uint32 `json:"ports"`
	// Persistent keeps the sandbox's disk as a snapshot at each stop.
	Persistent bool `json:"persistent"`
	// SnapshotExpirationMS is 0, never.
	SnapshotExpirationMS int64             `json:"snapshotExpiration"`
	KeepLast             keepLast          `json:"keepLastSnapshots"`
	Network              networkPolicy     `json:"networkPolicy"`
	Tags                 map[string]string `json:"tags"`
}

func (a *api) create(ctx context.Context, body createSandbox) (view, error) {
	var v view
	body.ProjectID = a.project
	err := a.call(ctx, http.MethodPost, "/v4/sandboxes", nil, body, &v)
	if err == nil && (v.Sandbox.Name != body.Name || v.Session.ID == "") {
		err = fmt.Errorf("vercel: a create of %s answered sandbox %q, session %q", body.Name, v.Sandbox.Name, v.Session.ID)
	}
	return v, capacity(err)
}

// capacity makes a refusal for the plan's limit of running sandboxes (429,
// "The concurrency limit has been exceeded", Vercel's API document)
// machine.ErrCapacity. A rate limit is a 429 too, and says so.
func capacity(err error) error {
	status, code := statusOf(err)
	if status == http.StatusTooManyRequests && !strings.Contains(code, "rate") {
		return fmt.Errorf("%w: %w", machine.ErrCapacity, err)
	}
	return err
}

func sandboxPath(name string) string { return "/v2/sandboxes/" + url.PathEscape(name) }

// read is the sandbox of a name, its current session and its URLs. It wakes
// nothing.
func (a *api) read(ctx context.Context, name string) (view, error) {
	var v view
	err := a.call(ctx, http.MethodGet, sandboxPath(name), url.Values{"projectId": {a.project}, "resume": {"false"}}, nil, &v)
	return named(v, name, err)
}

// resume starts a stopped sandbox as a new session, from its snapshot, and
// answers once it runs; one running is read.
func (a *api) resume(ctx context.Context, name string) (view, error) {
	var v view
	err := a.callWithin(ctx, againLimit, http.MethodGet, sandboxPath(name), url.Values{"projectId": {a.project}, "resume": {"true"}}, nil, &v)
	return named(v, name, capacity(err))
}

// named is a sandbox's view, refused where it is another's.
func named(v view, name string, err error) (view, error) {
	if err == nil && v.Sandbox.Name != name {
		err = fmt.Errorf("vercel: a read of sandbox %s answered %q", name, v.Sandbox.Name)
	}
	return v, err
}

// pageLimit is the most sandboxes a page lists.
const pageLimit = 50

// sandboxes lists the project's sandboxes of a tag, all pages. A cursor
// that comes back is an error, not the end.
func (a *api) sandboxes(ctx context.Context, tag, value string) ([]sandbox, error) {
	var out []sandbox
	seen := map[string]bool{}
	query := url.Values{"project": {a.project}, "tags": {tag + ":" + value}, "limit": {strconv.Itoa(pageLimit)}}
	for {
		var page struct {
			Sandboxes  []sandbox `json:"sandboxes"`
			Pagination struct {
				Next string `json:"next"`
			} `json:"pagination"`
		}
		if err := a.call(ctx, http.MethodGet, "/v2/sandboxes", query, nil, &page); err != nil {
			return nil, err
		}
		out = append(out, page.Sandboxes...)
		next := page.Pagination.Next
		if next == "" {
			return out, nil
		}
		if seen[next] {
			return nil, fmt.Errorf("vercel: its list of sandboxes does not end: it gave one cursor twice")
		}
		seen[next] = true
		query.Set("cursor", next)
	}
}

// setTimeout sets how long the sandbox's next sessions run.
func (a *api) setTimeout(ctx context.Context, name string, d time.Duration) error {
	return a.call(ctx, http.MethodPatch, sandboxPath(name), url.Values{"projectId": {a.project}}, map[string]int64{"timeout": d.Milliseconds()}, nil)
}

// remove deletes the sandbox, running or not, and has Vercel delete its
// snapshots, but one another sandbox runs from, in its own time.
func (a *api) remove(ctx context.Context, name string) error {
	return a.callWithin(ctx, againLimit, http.MethodDelete, sandboxPath(name), url.Values{"projectId": {a.project}, "deleteOrphanSnapshots": {"true"}}, nil, nil)
}

func sessionPath(id string) string { return "/v2/sandboxes/sessions/" + url.PathEscape(id) }

func (a *api) session(ctx context.Context, id string) (session, error) {
	var v view
	err := a.call(ctx, http.MethodGet, sessionPath(id), nil, nil, &v)
	if err == nil && v.Session.ID != id {
		err = fmt.Errorf("vercel: a read of session %s answered %q", id, v.Session.ID)
	}
	return v.Session, err
}

// stop stops a session, and answers once its disk is kept as a snapshot.
// One already stopped is no error. Vercel refuses the call without a JSON
// body (415, Dec 13, 2026).
func (a *api) stop(ctx context.Context, id string) (view, error) {
	var v view
	err := a.call(ctx, http.MethodPost, sessionPath(id)+"/stop", nil, struct{}{}, &v)
	return v, err
}

// setNetwork replaces a running session's firewall, and the one its sandbox
// starts with. A change of the sandbox's alone (PATCH) leaves the session's
// as it was.
func (a *api) setNetwork(ctx context.Context, id string, p networkPolicy) (session, error) {
	var v view
	err := a.call(ctx, http.MethodPost, sessionPath(id)+"/network-policy", nil, p, &v)
	return v.Session, err
}

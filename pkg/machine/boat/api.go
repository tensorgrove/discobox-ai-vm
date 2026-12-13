package boat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// api is Boat's REST API (https://docs.boat.dev/openapi/boat-v1.yaml).
type api struct {
	base string
	keys machine.KeySource
	http *http.Client
	// poll is how long a call waits before it is made again.
	poll time.Duration
}

var errNoKey = fmt.Errorf("boat: set %s to a Boat API key", APIKeyEnv)

func newAPI(cfg Config, keys machine.KeySource, transport http.RoundTripper, poll time.Duration) *api {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = defaultBaseURL
	}
	return &api{base: base + apiPath, keys: keys, poll: poll, http: &http.Client{Transport: transport, CheckRedirect: refuseRedirect}}
}

// refuseRedirect follows no redirect: every call carries the key, and the
// definition declares the one host it goes to.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("boat: refused a redirect to %s://%s%s: the driver follows none, so its key goes nowhere else", req.URL.Scheme, req.URL.Host, req.URL.Path)
}

const (
	// callTimeout bounds each call, its answer included. Boat held a
	// command to a guest that had powered itself off for 34 s before it
	// answered 504 (Dec 13, 2026).
	callTimeout = 2 * time.Minute
	// callTries is how often a call that is safe to make twice is made
	// while Boat does not serve it.
	callTries = 4
	// maxRateWait is the longest a rate limit is waited out: a minute's
	// window is, an hour's or a day's is an error.
	maxRateWait = 75 * time.Second
	// maxBody is the most of an answer that is read.
	maxBody = 16 << 20
)

// apiError is an error Boat answered with (ErrorEnvelope).
type apiError struct {
	Status  int
	Code    string
	Message string
	// RetryAfter is the answer's Retry-After, or zero.
	RetryAfter time.Duration
}

func (e *apiError) Error() string {
	if e.Code != "" && e.Code != e.Message {
		return fmt.Sprintf("boat: %s (%s, %d)", e.Message, e.Code, e.Status)
	}
	return fmt.Sprintf("boat: %s (%d)", e.Message, e.Status)
}

// statusOf is the status and the code Boat answered with, zero for an err
// it did not.
func statusOf(err error) (int, string) {
	if ae, ok := errors.AsType[*apiError](err); ok {
		return ae.Status, ae.Code
	}
	return 0, ""
}

func isNotFound(err error) bool { s, _ := statusOf(err); return s == http.StatusNotFound }

func hasCode(err error, code string) bool { _, c := statusOf(err); return c == code }

// unserved is a call Boat may not have seen, or may have served without
// answering: its transport failed, or a 502, 503 or 504 came back. A call
// refused for its key or a redirect never is.
func unserved(err error) bool {
	if status, _ := statusOf(err); status != 0 {
		return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
	}
	_, ok := errors.AsType[*url.Error](err)
	return ok
}

// call makes a call that is safe to make twice (a read, a delete, a write
// of a whole value, or a create under its idempotency key), again while
// Boat does not serve it.
func (a *api) call(ctx context.Context, method, path string, query url.Values, header map[string]string, in, out any) error {
	for try := 1; ; try++ {
		err := a.once(ctx, method, path, query, header, in, out)
		again := unserved(err) || hasCode(err, "idempotency_in_progress")
		if !again || try == callTries || ctx.Err() != nil {
			return err
		}
		if !sleep(ctx, a.poll) {
			return err
		}
	}
}

// once makes a call, and again only after a short rate limit, which made
// nothing happen.
func (a *api) once(ctx context.Context, method, path string, query url.Values, header map[string]string, in, out any) error {
	for try := 1; ; try++ {
		err := a.send(ctx, method, path, query, header, in, out)
		ae, ok := errors.AsType[*apiError](err)
		if !ok || ae.Code != "rate_limited" || ae.RetryAfter <= 0 || ae.RetryAfter > maxRateWait || try == 3 {
			return err
		}
		if !sleep(ctx, ae.RetryAfter) {
			return err
		}
	}
}

// sleep waits d, and reports whether ctx lasted.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// send makes one request with the key as its bearer, in as its JSON body,
// and decodes the answer into out.
func (a *api) send(ctx context.Context, method, path string, query url.Values, header map[string]string, in, out any) (err error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "boat %s %s", method, path) }()
	if a.keys == nil {
		return errNoKey
	}
	key, err := a.keys(ctx)
	if err != nil {
		return err
	}
	if key.Secret == "" {
		return errNoKey
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	u := a.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+key.Secret)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return fmt.Errorf("boat: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	switch {
	case resp.StatusCode >= 300:
		return statusError(errorOf(resp, raw))
	case err != nil:
		return fmt.Errorf("boat: %s %s: its answer: %w", method, path, &url.Error{Op: method, URL: a.base + path, Err: err})
	case len(raw) > maxBody:
		return fmt.Errorf("boat: %s %s answered more than %d MiB", method, path, maxBody>>20)
	case out == nil:
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("boat: %s %s: its answer: %w", method, path, err)
	}
	return nil
}

// errorOf reads Boat's error envelope, or else takes the body, or else the
// status, as the message.
func errorOf(resp *http.Response, raw []byte) *apiError {
	ae := &apiError{Status: resp.StatusCode}
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &body) == nil {
		ae.Code, ae.Message = body.Code, body.Message
	}
	if ae.Message == "" {
		ae.Message = strings.TrimSpace(string(raw[:min(len(raw), 4096)]))
	}
	if ae.Message == "" {
		ae.Message = resp.Status
	}
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		ae.RetryAfter = time.Duration(s) * time.Second
	}
	return ae
}

// statusError is the machine error an answer is, where there is one: a key
// refused, or without the action a call needs, is ErrUnauthorized; a limit
// on how many sandboxes run at once is ErrCapacity; a 502, 503 or 504 is
// ErrUnavailable.
func statusError(ae *apiError) error {
	switch {
	case ae.Status == http.StatusUnauthorized, ae.Status == http.StatusForbidden && ae.Code == "api_key_action_forbidden":
		return fmt.Errorf("%w: %w", machine.ErrUnauthorized, ae)
	case ae.Status == http.StatusTooManyRequests && ae.Code == "limit_reached":
		return fmt.Errorf("%w: %w", machine.ErrCapacity, ae)
	case ae.Status == http.StatusBadGateway, ae.Status == http.StatusServiceUnavailable, ae.Status == http.StatusGatewayTimeout:
		return fmt.Errorf("%w: %w", machine.ErrUnavailable, ae)
	}
	return ae
}

// sandbox is a sandbox as Boat reports it, with the fields the driver
// reads. It leaves out who made it, which names a person.
type sandbox struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	State    string            `json:"state"`
	Error    string            `json:"error"`
	Labels   map[string]string `json:"labels"`
	VCPU     int               `json:"vcpu"`
	MemoryGB float64           `json:"memoryGB"`
	Created  time.Time         `json:"createdAt"`
	// ArchiveAfter is when Boat stops it on its own, nil for never.
	ArchiveAfter *time.Time `json:"archiveAfter"`
	// DataExpired is when Boat deleted a stopped sandbox's disk.
	DataExpired *time.Time `json:"dataExpiredAt"`
	// Health is ok or degraded, and HealthReason says why.
	Health       string `json:"health"`
	HealthReason string `json:"healthReason"`
	// SSHEndpoint forwards to the guest's SSH server, HOST:PORT. A machine
	// with an IPv4 address of its own has none, and is reached at IP.
	SSHEndpoint string  `json:"sshEndpoint"`
	IP          string  `json:"ip"`
	Network     network `json:"network"`
	Stop        *stopOp `json:"stop"`
}

// sshAddr is where the guest's SSH server is reached, or "".
func (sb sandbox) sshAddr() string {
	if sb.SSHEndpoint == "" && sb.IP != "" {
		return net.JoinHostPort(sb.IP, "22")
	}
	return sb.SSHEndpoint
}

// stopOp is a sandbox's last stop: pending, failing, completed, superseded
// or failed.
type stopOp struct {
	Status string `json:"status"`
	Error  string `json:"error"`
}

// network is a sandbox's network policy.
type network struct {
	Mode    string   `json:"mode"`
	Allow   []string `json:"allow"`
	Inbound string   `json:"inbound"`
	// Status is none for no policy to enforce, pending, or enforced.
	Status string `json:"status"`
}

const (
	stateArchiving = "archiving"
	stateArchived  = "archived"
	stateError     = "error"
	stateCancelled = "cancelled" //nolint:misspell // Boat's spelling
)

// up is a sandbox whose machine runs: ready, idle (no agent of Boat's at
// work) or running.
func (sb sandbox) up() bool {
	return sb.State == "ready" || sb.State == "idle" || sb.State == "running"
}

// failed is a sandbox that will not run.
func (sb sandbox) failed() bool { return sb.State == stateError || sb.State == stateCancelled }

// settling is a sandbox on its way up: any state that is none of the
// others', so one Boat adds is waited on, within a bound.
func (sb sandbox) settling() bool {
	return !sb.up() && !sb.failed() && sb.State != stateArchiving && sb.State != stateArchived
}

func (sb sandbox) memory() uint64 { return uint64(sb.MemoryGB * (1 << 30)) }

// said is what Boat says went wrong with a sandbox, as an error's suffix.
func (sb sandbox) said() string {
	switch {
	case sb.Error != "":
		return ": " + sb.Error
	case sb.Stop != nil && sb.Stop.Error != "":
		return ": " + sb.Stop.Error
	}
	return ""
}

type labels map[string]string

// createBody is the body of POST /sandboxes, and of a fork, which takes no
// name and no visibility. Every setting an account or an environment has a
// default for is sent.
type createBody struct {
	Name string `json:"name,omitempty"`
	// From is a saved snapshot to make it from, in place of Boat's image.
	From   string `json:"from,omitempty"`
	Type   string `json:"type,omitempty"`
	Labels labels `json:"labels"`
	// TTL is how long until Boat stops the sandbox on its own: null is
	// never.
	TTL *int `json:"ttlSeconds"`
	// NoEnv keeps the account's key and secrets out of the guest.
	NoEnv      bool         `json:"noEnv"`
	Network    networkWrite `json:"network"`
	Visibility string       `json:"visibility,omitempty"`
	// Snapshots keeps Boat saving the disk as the sandbox runs, which a
	// stop that fails falls back to.
	Snapshots *bool `json:"snapshots,omitempty"`
}

// networkWrite is a whole network policy, as it is written.
type networkWrite struct {
	Mode    string   `json:"mode"`
	Allow   []string `json:"allow,omitempty"`
	Inbound string   `json:"inbound"`
}

// create makes a sandbox under an idempotency key, so a create that was
// not answered is asked again and answers the one sandbox.
func (a *api) create(ctx context.Context, key string, body createBody) (sandbox, error) {
	var out struct {
		Sandbox sandbox `json:"sandbox"`
	}
	err := a.call(ctx, http.MethodPost, "/sandboxes", nil, map[string]string{"Idempotency-Key": key}, body, &out)
	if err == nil && out.Sandbox.ID == "" {
		err = errors.New("boat: a create answered no sandbox")
	}
	return out.Sandbox, err
}

// fork makes a sandbox of another's disk, under an idempotency key. It
// starts running.
func (a *api) fork(ctx context.Context, src, key string, body createBody) (sandbox, error) {
	var out struct {
		Sandbox sandbox `json:"sandbox"`
	}
	err := a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(src)+"/fork", nil, map[string]string{"Idempotency-Key": key}, body, &out)
	if err == nil && out.Sandbox.ID == "" {
		err = errors.New("boat: a fork answered no sandbox")
	}
	return out.Sandbox, err
}

func (a *api) sandbox(ctx context.Context, id string) (sandbox, error) {
	var out struct {
		Sandbox sandbox `json:"sandbox"`
	}
	if err := a.call(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(id), nil, nil, nil, &out); err != nil {
		return sandbox{}, err
	}
	if out.Sandbox.ID == "" {
		return sandbox{}, fmt.Errorf("boat: a read of sandbox %s answered none", id)
	}
	return out.Sandbox, nil
}

// pageSize is the most sandboxes Boat lists at a time.
const pageSize = 200

// sandboxes lists every sandbox that has all of want's labels, every page
// of them. A cursor that comes back again fails the listing rather than
// read it forever.
func (a *api) sandboxes(ctx context.Context, want labels) ([]sandbox, error) {
	query := url.Values{"limit": {strconv.Itoa(pageSize)}}
	for k, v := range want {
		query.Add("label", k+"="+v)
	}
	var all []sandbox
	seen := map[string]bool{}
	for {
		var page struct {
			Sandboxes []sandbox `json:"sandboxes"`
			PageInfo  struct {
				NextCursor string `json:"nextCursor"`
				HasMore    bool   `json:"hasMore"`
			} `json:"pageInfo"`
		}
		if err := a.call(ctx, http.MethodGet, "/sandboxes", query, nil, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Sandboxes...)
		next := page.PageInfo.NextCursor
		if !page.PageInfo.HasMore || next == "" {
			return all, nil
		}
		if seen[next] {
			return nil, errors.New("boat: the listing of sandboxes repeats a page")
		}
		seen[next] = true
		query.Set("cursor", next)
	}
}

// change is the body of PATCH /sandboxes/{id}: what is left out stays.
type change struct {
	Name string `json:"name,omitempty"`
	// TTL stops the sandbox that long from now, and never sooner than it
	// would have (ExtendOnly).
	TTL        *int `json:"ttlSeconds,omitempty"`
	ExtendOnly bool `json:"extendOnly,omitempty"`
}

func (a *api) patch(ctx context.Context, id string, c change) error {
	return a.call(ctx, http.MethodPatch, "/sandboxes/"+url.PathEscape(id), nil, nil, c, nil)
}

// remove deletes a sandbox, whatever its state. One gone is no error.
func (a *api) remove(ctx context.Context, id string) error {
	err := a.call(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id), nil, map[string]string{"X-Ascii-Confirm-Delete": id}, nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

// stop asks Boat to save the sandbox's disk as it is and stop it. One
// stopping or stopped already is no error. With force, Boat keeps its last
// save where it can't make another.
func (a *api) stop(ctx context.Context, id string, force bool) error {
	body := map[string]bool{"exact": true}
	if force {
		body = map[string]bool{"force": true}
	}
	return a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/stop", nil, nil, body, nil)
}

// resume starts a stopped sandbox. It answers whether the machine it was
// stopped on was still there, its memory and processes with it.
func (a *api) resume(ctx context.Context, id string, ttl *int) (warm bool, err error) {
	var out struct {
		Status string `json:"status"`
	}
	body := struct {
		TTL   *int `json:"ttlSeconds"`
		NoEnv bool `json:"noEnv"`
	}{ttl, true}
	// A resume asked twice answers the sandbox running, which reads as
	// warm: the guest is then rebooted, which a fresh start survives.
	err = a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/resume", nil, nil, body, &out)
	return out.Status == "running", err
}

// recover asks Boat to bring back a guest that does not answer.
func (a *api) recover(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/recover", nil, nil, nil, nil)
}

// setNetwork replaces a sandbox's network policy.
func (a *api) setNetwork(ctx context.Context, id string, w networkWrite) error {
	return a.call(ctx, http.MethodPut, "/sandboxes/"+url.PathEscape(id)+"/network", nil, nil, w, nil)
}

// command runs a shell command in the guest as root, and answers its exit
// code and output, which Boat gives as text: bytes that are not UTF-8 are
// lost, so nothing but the driver's own setup runs this way. The command
// must be safe to run twice.
func (a *api) command(ctx context.Context, id, line string) (code int, stdout, stderr string, err error) {
	var out struct {
		ExitCode *int   `json:"exitCode"`
		Stdout   string `json:"stdout"`
		Stderr   string `json:"stderr"`
	}
	body := map[string]any{"command": line, "user": "root", "timeoutSeconds": 60}
	if err := a.once(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/commands", nil, nil, body, &out); err != nil {
		return -1, "", "", err
	}
	if out.ExitCode == nil {
		return -1, "", "", errors.New("boat: a command ended with no exit code")
	}
	return *out.ExitCode, out.Stdout, out.Stderr, nil
}

// host publishes a guest port at a URL anyone with the URL reaches.
func (a *api) host(ctx context.Context, id string, port uint32) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	err := a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/host", nil, nil, map[string]any{"port": port, "public": true}, &out)
	return out.URL, err
}

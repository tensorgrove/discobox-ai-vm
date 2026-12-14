package e2b

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

var errNoKey = fmt.Errorf("e2b: no key: set %s to a project API key from the E2B dashboard", APIKeyEnv)

// api is E2B's control plane (its OpenAPI spec, read Dec 14, 2026), called
// with the key, and each sandbox's envd (envd.go), called with that
// sandbox's token.
type api struct {
	base   string
	domain string
	keys   machine.KeySource
	http   *http.Client
	// runFor is the longest run to ask for, in seconds, once E2B has said
	// what the plan allows (withRunTime).
	runFor atomic.Int64
	// poll is how often a wait reads again.
	poll time.Duration
}

func newAPI(cfg Config, keys machine.KeySource, transport *http.Transport) *api {
	// HTTP/1.1 alone: over HTTP/2 one output stream its reader has not
	// drained can hold back every call that shares its connection.
	transport = transport.Clone()
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if transport.TLSClientConfig != nil {
		transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
	transport.MaxIdleConnsPerHost = 8
	a := &api{base: strings.TrimRight(cfg.BaseURL, "/"), domain: cfg.Domain, keys: keys, poll: pollEvery,
		http: &http.Client{Transport: transport, CheckRedirect: refuseRedirect}}
	a.runFor.Store(longestRun)
	return a
}

// refuseRedirect follows no redirect: every call carries a credential, and
// the definition says where each goes.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("e2b: refused a redirect to %s://%s%s: the driver follows none, so its credentials go nowhere else", req.URL.Scheme, req.URL.Host, req.URL.Path)
}

// callTimeout bounds each control plane call, its retries of a 429 included.
const callTimeout = 2 * time.Minute

// apiError is an error E2B answered with.
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("e2b: %s (%s, %d)", e.Message, e.Code, e.Status)
	}
	return fmt.Sprintf("e2b: %s (%d)", e.Message, e.Status)
}

func statusOf(err error) int {
	if ae, ok := errors.AsType[*apiError](err); ok {
		return ae.Status
	}
	return 0
}

func isNotFound(err error) bool { return statusOf(err) == http.StatusNotFound }

func says(err error, text string) bool {
	ae, ok := errors.AsType[*apiError](err)
	return ok && strings.Contains(ae.Message, text)
}

// mayHaveHappened is a call that failed without E2B refusing it.
func mayHaveHappened(err error) bool {
	s := statusOf(err)
	return s == 0 || s >= 500
}

// statusError is the error an answer of 300 or over is. The plan's cap on
// running sandboxes is machine.ErrCapacity.
func statusError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var body struct {
		// Code is a number on the control plane and a word from envd.
		Code      json.RawMessage `json:"code"`
		ErrorCode string          `json:"error_code"`
		Message   string          `json:"message"`
	}
	ae := &apiError{Status: resp.StatusCode}
	if json.Unmarshal(raw, &body) == nil {
		ae.Code, ae.Message = body.ErrorCode, body.Message
	}
	if ae.Message == "" {
		ae.Message = strings.TrimSpace(string(raw))
	}
	if ae.Message == "" {
		ae.Message = resp.Status
	}
	switch s := ae.Status; {
	case s == http.StatusUnauthorized || s == http.StatusForbidden:
		return fmt.Errorf("%w: %w", machine.ErrUnauthorized, ae)
	case s == http.StatusBadGateway || s == http.StatusServiceUnavailable || s == http.StatusGatewayTimeout:
		return fmt.Errorf("%w: %w", machine.ErrUnavailable, ae)
	case s == http.StatusTooManyRequests && strings.Contains(ae.Message, "concurrent"):
		return fmt.Errorf("%w: %w", machine.ErrCapacity, ae)
	}
	return ae
}

// call is a control plane call: in sent as JSON (none when nil), the answer
// decoded into out (skipped when nil). A call E2B's rate limit refused was
// not done, and is made again when it says.
func (a *api) call(ctx context.Context, method, path string, header map[string]string, in, out any) (http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	for {
		h, err := a.callOnce(ctx, method, path, header, in, out)
		if statusOf(err) != http.StatusTooManyRequests || errors.Is(err, machine.ErrCapacity) {
			return h, err
		}
		wait := time.Second
		if s, perr := strconv.Atoi(h.Get("Retry-After")); perr == nil && s > 0 {
			wait = time.Duration(s) * time.Second
		}
		select {
		case <-ctx.Done():
			return h, err
		case <-time.After(wait):
		}
	}
}

func (a *api) callOnce(ctx context.Context, method, path string, header map[string]string, in, out any) (_ http.Header, err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "e2b %s %s", method, path) }()
	if a.keys == nil {
		return nil, errNoKey
	}
	key, err := a.keys(ctx)
	if err != nil {
		return nil, err
	}
	if key.Secret == "" {
		return nil, errNoKey
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", key.Secret)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("e2b: %s %s: %w", method, req.URL.Path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return resp.Header, statusError(resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return resp.Header, nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out); err != nil {
		return resp.Header, fmt.Errorf("e2b: %s %s: its answer: %w", method, req.URL.Path, err)
	}
	return resp.Header, nil
}

// sandbox is a sandbox as E2B reports it, with the fields the driver reads.
// A listing has no network, pause mode, or token: only a read by ID does.
type sandbox struct {
	ID       string            `json:"sandboxID"`
	Template string            `json:"templateID"`
	State    string            `json:"state"`
	Started  time.Time         `json:"startedAt"`
	CPUs     int               `json:"cpuCount"`
	MemoryMB uint64            `json:"memoryMB"`
	Metadata map[string]string `json:"metadata"`
	Network  network           `json:"network"`
	Token    string            `json:"envdAccessToken"`
	// PauseMode is what a pause saved: "full", its memory too, or
	// "filesystem". It is absent while the sandbox is still pausing.
	PauseMode string `json:"pauseMode"`
	// Unresponsive is a sandbox paused while its envd did not answer, which
	// E2B resumes only by booting it from its disk.
	Unresponsive bool `json:"envdUnresponsiveAtPause"`
}

// network is a sandbox's network settings. AllowPublic and ExposeLocalhost
// are set at create alone.
type network struct {
	AllowPublic     *bool     `json:"allowPublicTraffic,omitempty"`
	ExposeLocalhost *bool     `json:"exposeLocalhostPorts,omitempty"`
	AllowOut        []string  `json:"allowOut,omitempty"`
	DenyOut         []string  `json:"denyOut,omitempty"`
	DNSServers      *[]string `json:"dnsServers,omitempty"`
}

type newSandbox struct {
	Template        string            `json:"templateID"`
	Timeout         int64             `json:"timeout"`
	AutoPause       bool              `json:"autoPause"`
	AutoPauseMemory bool              `json:"autoPauseMemory"`
	AutoResume      autoResume        `json:"autoResume"`
	Metadata        map[string]string `json:"metadata"`
	Network         network           `json:"network"`
}

type autoResume struct {
	Enabled bool `json:"enabled"`
}

const (
	stateRunning = "running"
	statePaused  = "paused"
	pauseFull    = "full"
)

// longestRun is the run asked for first: Pro's 24 hours.
const longestRun = 24 * 60 * 60

var runCap = regexp.MustCompile(`[Tt]imeout cannot be greater than (\d+) hours?`)

// withRunTime makes a call that starts a run, asking for the longest the
// plan allows. E2B refuses a longer one and says what it allows ("Timeout
// cannot be greater than 1 hours", Dec 14, 2026), which is then asked for.
func (a *api) withRunTime(call func(seconds int64) error) error {
	asked := a.runFor.Load()
	err := call(asked)
	ae, ok := errors.AsType[*apiError](err)
	if !ok || ae.Status != http.StatusBadRequest {
		return err
	}
	m := runCap.FindStringSubmatch(ae.Message)
	if m == nil {
		return err
	}
	hours, perr := strconv.ParseInt(m[1], 10, 32)
	if perr != nil || hours < 1 || hours*3600 >= asked {
		return err
	}
	a.runFor.Store(hours * 3600)
	return call(hours * 3600)
}

// create makes a sandbox, which runs when it answers. The same key with the
// same body answers the same sandbox.
func (a *api) create(ctx context.Context, body newSandbox, key string) (sandbox, error) {
	var sb sandbox
	err := a.withRunTime(func(seconds int64) error {
		body.Timeout = seconds
		// The key goes with the body: another body needs another key.
		_, err := a.call(ctx, http.MethodPost, "/v2/sandboxes", map[string]string{"Idempotency-Key": fmt.Sprintf("%s-%d", key, seconds)}, body, &sb)
		return err
	})
	if err == nil && sb.ID == "" {
		err = errors.New("e2b: a create answered no sandbox")
	}
	return sb, err
}

func (a *api) sandbox(ctx context.Context, id string) (sandbox, error) {
	var sb sandbox
	_, err := a.call(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(id), nil, nil, &sb)
	if err == nil && sb.ID == "" {
		err = fmt.Errorf("e2b: a read of sandbox %s answered none", id)
	}
	return sb, err
}

// connect starts a sandbox: from its memory, or with cold, by booting its
// disk. One running is left so.
func (a *api) connect(ctx context.Context, id string, cold bool) error {
	return a.withRunTime(func(seconds int64) error {
		body := map[string]any{"timeout": seconds}
		if cold {
			body["memory"] = false
		}
		_, err := a.call(ctx, http.MethodPost, "/v2/sandboxes/"+url.PathEscape(id)+"/connect", nil, body, nil)
		return err
	})
}

func (a *api) pause(ctx context.Context, id string, memory bool) error {
	_, err := a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/pause", nil, map[string]bool{"memory": memory}, nil)
	return err
}

func (a *api) delete(ctx context.Context, id string) error {
	_, err := a.call(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id), nil, nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

// setNetwork replaces a running sandbox's egress rules. Whether its URLs are
// public is not among them, and stays.
func (a *api) setNetwork(ctx context.Context, id string, n network) error {
	_, err := a.call(ctx, http.MethodPut, "/sandboxes/"+url.PathEscape(id)+"/network", nil, n, nil)
	return err
}

// paged reads every page of a listing at path, whose query is q.
func paged[T any](ctx context.Context, a *api, path string, q url.Values) ([]T, error) {
	var all []T
	seen := map[string]bool{}
	q.Set("limit", "100")
	for {
		var page []T
		h, err := a.call(ctx, http.MethodGet, path+"?"+q.Encode(), nil, nil, &page)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		next := h.Get("X-Next-Token")
		if next == "" {
			return all, nil
		}
		if seen[next] {
			return nil, fmt.Errorf("e2b: %s gave the same page twice", path)
		}
		seen[next] = true
		q.Set("nextToken", next)
	}
}

// sandboxes lists the sandboxes, running and paused, whose metadata holds
// every pair of meta. It asks twice and merges the answers: a listing was
// seen to miss a sandbox it had shown a moment before (Dec 11, 2026).
func (a *api) sandboxes(ctx context.Context, meta map[string]string) ([]sandbox, error) {
	pairs := url.Values{}
	for k, v := range meta {
		pairs.Set(k, v)
	}
	var out []sandbox
	seen := map[string]bool{}
	for range 2 {
		page, err := paged[sandbox](ctx, a, "/v2/sandboxes", url.Values{"metadata": {pairs.Encode()}, "state": {stateRunning + "," + statePaused}})
		if err != nil {
			return nil, err
		}
		for _, sb := range page {
			if !seen[sb.ID] {
				seen[sb.ID] = true
				out = append(out, sb)
			}
		}
	}
	return out, nil
}

// snapshotInfo is a snapshot as E2B lists it: its ID is its name, with the
// project's before it and a tag after.
type snapshotInfo struct {
	ID string `json:"snapshotID"`
}

// name is the snapshot's own name: PROJECT/NAME:TAG without the rest.
func (s snapshotInfo) name() string {
	name := s.ID[strings.LastIndexByte(s.ID, '/')+1:]
	name, _, _ = strings.Cut(name, ":")
	return name
}

// snapshot saves a running sandbox's disk under name.
func (a *api) snapshot(ctx context.Context, id, name string) error {
	_, err := a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/snapshots",
		map[string]string{"Idempotency-Key": name}, map[string]any{"name": name, "memory": false}, nil)
	return err
}

// snapshots lists the project's snapshots whose name starts with prefix.
// E2B filters by whole names alone.
func (a *api) snapshots(ctx context.Context, prefix string) ([]snapshotInfo, error) {
	all, err := paged[snapshotInfo](ctx, a, "/snapshots", url.Values{})
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, s := range all {
		if strings.HasPrefix(s.name(), prefix) {
			out = append(out, s)
		}
	}
	return out, nil
}

// deleteSnapshot deletes a snapshot, which E2B keeps as a template. One that
// a sandbox was made from is refused, machine.ErrInUse, while that exists.
func (a *api) deleteSnapshot(ctx context.Context, s snapshotInfo) error {
	_, err := a.call(ctx, http.MethodDelete, "/templates/"+url.PathEscape(s.ID), nil, nil, nil)
	switch {
	case isNotFound(err):
		return nil
	case statusOf(err) == http.StatusBadRequest && says(err, "sandboxes using it"):
		return fmt.Errorf("%w: %w", machine.ErrInUse, err)
	}
	return err
}

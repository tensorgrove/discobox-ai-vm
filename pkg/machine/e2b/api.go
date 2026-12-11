package e2b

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
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// errNoKey names the fix, since Check is where a user meets it first.
var errNoKey = fmt.Errorf("e2b: no key: set %s to an API key from the E2B dashboard", APIKeyEnv)

// api is E2B's REST API (spec/openapi.yml in github.com/e2b-dev/E2B, read
// Dec 11, 2026), called with the key, and each sandbox's envd (envd.go),
// called with the access token E2B gives that sandbox.
type api struct {
	base   string
	domain string
	keys   machine.KeySource
	http   *http.Client
}

func newAPI(cfg Config, keys machine.KeySource, transport *http.Transport) *api {
	base := defaultBaseURL
	if cfg.BaseURL != "" {
		base = strings.TrimRight(cfg.BaseURL, "/")
	}
	domain := defaultDomain
	if cfg.Domain != "" {
		domain = cfg.Domain
	}
	// HTTP/1.1 alone, so one process's output stream that its reader has
	// not drained holds back no other call (daytona/REVIEW.md: HTTP/2
	// streams on one connection starve one another).
	if transport != nil {
		transport = transport.Clone()
		transport.ForceAttemptHTTP2 = false
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		if transport.TLSClientConfig != nil {
			transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
	}
	// No client-wide Timeout: it would cut a process's output stream off.
	// A JSON call is bounded by callTimeout instead, and a stream by its
	// caller.
	return &api{base: base, domain: domain, keys: keys, http: &http.Client{Transport: transport, CheckRedirect: refuseRedirect}}
}

// refuseRedirect follows no redirect: every call carries the key or a
// sandbox's token, and the definition declares where each goes.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("e2b: refused a redirect to %s://%s%s: the driver follows none, so its credentials go nowhere else", req.URL.Scheme, req.URL.Host, req.URL.Path)
}

// callTimeout bounds each JSON call, answer included.
const callTimeout = 2 * time.Minute

// apiError is an error E2B answered with: its HTTP status, and the
// message and semantic code of its body (Error).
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

// unavailable reports an HTTP status that says E2B, or its gateway, could
// not serve the request for now: machine.ErrUnavailable. Not 500 or 429
// (archil/DESIGN.md).
func unavailable(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// mayHaveHappened is a call that failed without E2B refusing it: one that
// never answered, or that a gateway answered for it.
func mayHaveHappened(err error) bool {
	status := statusOf(err)
	return status == 0 || status >= 500
}

// call is an API call: in sent as JSON (none when nil), the answer decoded
// into out (skipped when nil).
func (a *api) call(ctx context.Context, method, path string, query url.Values, header http.Header, in, out any) (http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	key, err := a.key(ctx)
	if err != nil {
		return nil, err
	}
	h := http.Header{}
	maps.Copy(h, header)
	h.Set("X-API-Key", key)
	resp, err := a.send(ctx, method, a.base+path, query, h, in)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return resp.Header, decodeBody(resp, out)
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

// send makes one request with header, in as its JSON body. An answer of
// 300 or over is an error: a 401 or 403 is machine.ErrUnauthorized, a 502,
// 503 or 504 machine.ErrUnavailable, and a 429 at the team's sandbox cap
// machine.ErrCapacity.
func (a *api) send(ctx context.Context, method, u string, query url.Values, header http.Header, in any) (resp *http.Response, err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "e2b %s %s", method, u) }()
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	maps.Copy(req.Header, header)
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err = a.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("e2b: %s %s: %w", method, req.URL.Path, err)
	}
	if resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return nil, statusError(errorOf(resp.StatusCode, raw, resp.Status))
}

// errorOf reads E2B's error body, {"code", "message", "error_code"}, or
// else takes the body, or else the status, as the message.
func errorOf(status int, raw []byte, statusText string) *apiError {
	var body struct {
		Message   string `json:"message"`
		ErrorCode string `json:"error_code"`
	}
	ae := &apiError{Status: status}
	if json.Unmarshal(raw, &body) == nil {
		ae.Code, ae.Message = body.ErrorCode, body.Message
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
	case ae.Status == http.StatusTooManyRequests && strings.Contains(strings.ToLower(ae.Message), "concurrent"):
		return fmt.Errorf("%w: %w", machine.ErrCapacity, ae)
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
		return fmt.Errorf("e2b: %s %s answered more than %d MiB", resp.Request.Method, resp.Request.URL.Path, maxBody>>20)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

const (
	stateRunning = "running"
	statePaused  = "paused"
	// pauseFull is a pause that kept the sandbox's memory; pauseFilesystem
	// one that kept its disk alone, which a resume boots from.
	pauseFull       = "full"
	pauseFilesystem = "filesystem"
)

// sandbox is a sandbox as E2B reports it (SandboxDetail, ListedSandbox,
// Sandbox), with the fields the driver reads.
type sandbox struct {
	ID         string            `json:"sandboxID"`
	TemplateID string            `json:"templateID"`
	Alias      string            `json:"alias"`
	State      string            `json:"state"`
	PauseMode  string            `json:"pauseMode"`
	Metadata   map[string]string `json:"metadata"`
	CPUs       int               `json:"cpuCount"`
	MemoryMiB  uint64            `json:"memoryMB"`
	Started    time.Time         `json:"startedAt"`
	Domain     string            `json:"domain"`
	// EnvdToken is what envd is called with: answered by a create and a
	// connect, and by a read of one sandbox.
	EnvdToken string         `json:"envdAccessToken"`
	Network   *networkConfig `json:"network"`
	Lifecycle *lifecycle     `json:"lifecycle"`
}

type lifecycle struct {
	AutoResume bool   `json:"autoResume"`
	OnTimeout  string `json:"onTimeout"`
}

// networkConfig is a sandbox's egress rules (SandboxNetworkConfig): with a
// fence, every address denied (denyOut 0.0.0.0/0) but allowOut's.
type networkConfig struct {
	AllowOut []string `json:"allowOut,omitempty"`
	DenyOut  []string `json:"denyOut,omitempty"`
	// AllowPublicTraffic opens the sandbox's URLs to requests without its
	// traffic token. Omitted, the team's default applies, which a team can
	// set to false; a PUT of the egress rules leaves it as it was (Dec 11,
	// 2026).
	AllowPublicTraffic *bool `json:"allowPublicTraffic,omitempty"`
}

// denyAll is the deny rule a fence carries: everything not allowed.
const denyAll = "0.0.0.0/0"

// runLimit is the most a sandbox runs between starts, in seconds: an hour,
// the most E2B's hobby plan allows. It is then paused with its disk alone,
// so it reads stopped, as a VM whose provider stopped it, and Start boots it
// again. Every Start and Attach restarts it (api.renew).
const runLimit = 3600

// newSandbox is a create (NewSandboxV2).
type newSandbox struct {
	TemplateID      string            `json:"templateID"`
	Timeout         int               `json:"timeout"`
	AutoPause       bool              `json:"autoPause"`
	AutoPauseMemory bool              `json:"autoPauseMemory"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	Network         *networkConfig    `json:"network,omitempty"`
}

func (a *api) createSandbox(ctx context.Context, body newSandbox, idempotencyKey string) (sandbox, error) {
	var sb sandbox
	_, err := a.call(ctx, http.MethodPost, "/v2/sandboxes", nil, http.Header{"Idempotency-Key": {idempotencyKey}}, body, &sb)
	return sb, err
}

func (a *api) sandbox(ctx context.Context, id string) (sandbox, error) {
	var sb sandbox
	_, err := a.call(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(id), nil, nil, nil, &sb)
	return sb, err
}

// sandboxes lists every running and paused sandbox with metadata,
// following the listing's pages to the end.
func (a *api) sandboxes(ctx context.Context, metadata map[string]string) ([]sandbox, error) {
	q := url.Values{"state": {stateRunning + "," + statePaused}, "limit": {"100"}}
	if len(metadata) > 0 {
		pairs := url.Values{}
		for k, v := range metadata {
			pairs.Set(k, v)
		}
		q.Set("metadata", pairs.Encode())
	}
	var all []sandbox
	seen := map[string]bool{}
	for {
		var page []sandbox
		h, err := a.call(ctx, http.MethodGet, "/v2/sandboxes", q, nil, nil, &page)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		next := h.Get("X-Next-Token")
		if next == "" {
			return all, nil
		}
		if seen[next] {
			return nil, fmt.Errorf("e2b: the sandbox listing repeated its cursor %q", next)
		}
		seen[next] = true
		q.Set("nextToken", next)
	}
}

func (a *api) deleteSandbox(ctx context.Context, id string) error {
	_, err := a.call(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id), nil, nil, nil, nil)
	return err
}

// pause pauses a running sandbox, keeping its memory or its disk alone.
func (a *api) pause(ctx context.Context, id string, memory bool) error {
	_, err := a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/pause", nil, nil, map[string]bool{"memory": memory}, nil)
	return err
}

// connect resumes a paused sandbox, or renews a running one's timeout, and
// answers its access token.
func (a *api) connect(ctx context.Context, id string) (sandbox, error) {
	var sb sandbox
	_, err := a.call(ctx, http.MethodPost, "/v2/sandboxes/"+url.PathEscape(id)+"/connect", nil, nil, map[string]int{"timeout": runLimit}, &sb)
	return sb, err
}

// renew restarts a running sandbox's countdown to its pause.
func (a *api) renew(ctx context.Context, id string) error {
	_, err := a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/timeout", nil, nil, map[string]int{"timeout": runLimit}, nil)
	return err
}

func (a *api) setNetwork(ctx context.Context, id string, n networkConfig) error {
	_, err := a.call(ctx, http.MethodPut, "/sandboxes/"+url.PathEscape(id)+"/network", nil, nil, n, nil)
	return err
}

// snapshot is a persistent snapshot (SnapshotInfo): a template a sandbox
// can be made from.
type snapshot struct {
	ID    string   `json:"snapshotID"`
	Names []string `json:"names"`
}

// alias is the snapshot's name without its team's namespace or its tag:
// what it was named, and what deletes it.
func (s snapshot) alias() string {
	name := s.ID
	if len(s.Names) > 0 {
		name = s.Names[0]
	}
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.Index(name, ":"); i >= 0 {
		name = name[:i]
	}
	return name
}

// takeSnapshot snapshots a running sandbox's disk under name.
func (a *api) takeSnapshot(ctx context.Context, id, name, idempotencyKey string) (snapshot, error) {
	var s snapshot
	_, err := a.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/snapshots",
		url.Values{"idempotencyKey": {idempotencyKey}}, nil, map[string]any{"name": name, "memory": false}, &s)
	return s, err
}

// snapshots lists every snapshot of the team, named name where it is not
// empty, following the listing's pages to the end.
func (a *api) snapshots(ctx context.Context, name string) ([]snapshot, error) {
	q := url.Values{"limit": {"100"}}
	if name != "" {
		q.Set("name", name)
	}
	var all []snapshot
	seen := map[string]bool{}
	for {
		var page []snapshot
		h, err := a.call(ctx, http.MethodGet, "/snapshots", q, nil, nil, &page)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		next := h.Get("X-Next-Token")
		if next == "" {
			break
		}
		if seen[next] {
			return nil, fmt.Errorf("e2b: the snapshot listing repeated its cursor %q", next)
		}
		seen[next] = true
		q.Set("nextToken", next)
	}
	if name != "" {
		// The filter takes a name or an ID; keep the name's alone.
		all = slices.DeleteFunc(all, func(s snapshot) bool { return s.alias() != name })
	}
	return all, nil
}

// deleteSnapshot deletes a snapshot by its alias. E2B refuses it (400)
// while a running sandbox was made from it.
func (a *api) deleteSnapshot(ctx context.Context, alias string) error {
	_, err := a.call(ctx, http.MethodDelete, "/templates/"+url.PathEscape(alias), nil, nil, nil, nil)
	return err
}

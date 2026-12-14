package daytona

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// errNoKey names the fix, since Check is where a user meets it first.
var errNoKey = fmt.Errorf("daytona: no key: set %s to a project API key from the Daytona dashboard", APIKeyEnv)

const (
	// callLimit bounds one control plane call. Every one answers in a
	// second or two (Dec 13, 2026), so one that hangs is given up while its
	// caller still has time to ask again.
	callLimit = 45 * time.Second
	// callTries is how many times a call that is safe to repeat is made
	// while Daytona can't serve it.
	callTries = 4
	// retryBackoff is the wait after the first failed try; each later one
	// is that much longer.
	retryBackoff = 300 * time.Millisecond
)

// api is Daytona's control plane over REST, as its OpenAPI document gives
// it, and the toolbox in each running sandbox (toolbox.go). It asks keys for
// the key on every control plane call, and sends it nowhere else.
type api struct {
	base, region string
	keys         machine.KeySource
	http         *http.Client
	// guest calls toolboxes, over HTTP/1.1, so one output stream never holds
	// up another. It has no limit of its own: a stream lasts as long as its
	// command.
	guest *http.Client

	mu     sync.Mutex
	tokens map[string]accessToken
}

func newAPI(cfg Config, machineCfg machine.Config) *api {
	base := cfg.BaseURL
	if base == "" {
		base = "https://" + apiHost
	}
	guest := machineCfg.HTTPTransport()
	guest.ForceAttemptHTTP2 = false
	guest.Protocols = new(http.Protocols)
	guest.Protocols.SetHTTP1(true)
	guest.MaxIdleConnsPerHost = 16
	return &api{
		base: strings.TrimRight(base, "/"), region: cfg.Region, keys: machineCfg.Keys,
		http: &http.Client{Transport: machineCfg.HTTPTransport()}, guest: &http.Client{Transport: guest},
		tokens: map[string]accessToken{},
	}
}

// apiError is an error Daytona answered with, from its control plane, the
// proxy in front of a guest, or the toolbox in it.
type apiError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Source  string `json:"source"`
}

func (e *apiError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s (%s, %d)", e.Message, e.Code, e.Status)
	}
	return fmt.Sprintf("%s (%d)", e.Message, e.Status)
}

func statusOf(err error) int {
	if ae, ok := errors.AsType[*apiError](err); ok {
		return ae.Status
	}
	return 0
}

func codeOf(err error) string {
	if ae, ok := errors.AsType[*apiError](err); ok {
		return ae.Code
	}
	return ""
}

func isNotFound(err error) bool { return statusOf(err) == http.StatusNotFound }
func isConflict(err error) bool { return statusOf(err) == http.StatusConflict }

// answered reads a failed response as the error it is: a key refused, or one
// that may not do what was asked, machine.ErrUnauthorized; a plan's limit
// reached, machine.ErrCapacity; a gateway that could not serve it,
// machine.ErrUnavailable.
func answered(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	ae := &apiError{Status: resp.StatusCode}
	if json.Unmarshal(raw, ae) != nil || ae.Message == "" {
		ae.Message = strings.TrimSpace(string(raw[:min(len(raw), 500)]))
		if ae.Message == "" {
			ae.Message = resp.Status
		}
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: %w", machine.ErrUnauthorized, ae)
	case ae.Code == "LIMIT_EXCEEDED":
		return fmt.Errorf("%w: %w", machine.ErrCapacity, ae)
	case resp.StatusCode == http.StatusBadGateway, resp.StatusCode == http.StatusServiceUnavailable, resp.StatusCode == http.StatusGatewayTimeout:
		return fmt.Errorf("%w: %w", machine.ErrUnavailable, ae)
	}
	return ae
}

// call sends in as JSON (none when nil) to the control plane and decodes the
// answer into out (skipped when nil).
func (a *api) call(ctx context.Context, method, path string, query url.Values, in, out any) error {
	return a.do(ctx, method, path, query, nil, in, out)
}

func (a *api) do(ctx context.Context, method, path string, query url.Values, header http.Header, in, out any) (err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "daytona %s %s", method, path) }()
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
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	u := a.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	resp, err := send(ctx, a.http, method, u, "Bearer "+key.Secret, header, in)
	if err != nil {
		return fmt.Errorf("daytona: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("daytona: %w", answered(resp))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("daytona: %s %s: %w", method, path, err)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("daytona: %s %s answered what is not its JSON: %w", method, path, err)
	}
	return nil
}

// send makes one request.
func send(ctx context.Context, client *http.Client, method, u, authorization string, header http.Header, in any) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	maps.Copy(req.Header, header)
	req.Header.Set("Authorization", authorization)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return client.Do(req)
}

// again reports whether a call that failed with err, and is safe to repeat,
// is worth repeating: Daytona never answered it, or answered that it could
// not serve it, or not so fast.
func again(err error) bool {
	if _, ok := errors.AsType[*final](err); ok {
		return false
	}
	if err == nil || errors.Is(err, errNoKey) || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, machine.ErrCapacity) {
		return false
	}
	status := statusOf(err)
	return status == 0 || status == http.StatusTooManyRequests || errors.Is(err, machine.ErrUnavailable)
}

// final is an error repeat does not run its op again after.
type final struct{ err error }

func (f *final) Error() string { return f.err.Error() }
func (f *final) Unwrap() error { return f.err }

// repeat runs op, which is safe to run again, until it works, fails for
// good, or has been tried callTries times.
func repeat(ctx context.Context, op func() error) error {
	for try := 1; ; try++ {
		err := op()
		if !again(err) || try == callTries || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(try) * retryBackoff):
		}
	}
}

// get is a read, repeated while Daytona can't serve it.
func (a *api) get(ctx context.Context, path string, query url.Values, out any) error {
	return repeat(ctx, func() error { return a.call(ctx, http.MethodGet, path, query, nil, out) })
}

// sandbox is a sandbox as Daytona reports it, with the fields the driver
// reads.
type sandbox struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Status    string            `json:"status"`
	Error     string            `json:"error"`
	Cores     float64           `json:"cores_max"`
	MemoryMiB uint64            `json:"memory_max_mib"`
	Created   time.Time         `json:"created_at"`
	Started   time.Time         `json:"started_at"`
	Labels    map[string]string `json:"labels"`
	Toolbox   string            `json:"toolbox_proxy_url"`
	Lifecycle struct {
		TimeoutAt time.Time `json:"timeout_at"`
	} `json:"lifecycle_policy"`
}

// lifecycle is what happens to a sandbox left alone. Daytona ends a running
// sandbox's session at most 24 hours after its last start, or after the
// timeout was last set, and can't be told not to: it is paused then, its
// memory kept. Nothing else is done to it.
type lifecycle struct {
	TimeoutSeconds    int    `json:"timeout_seconds"`
	OnTimeout         string `json:"on_timeout"`
	IdleExpirySeconds int    `json:"idle_expiry_seconds"`
	WakeOnRequest     bool   `json:"wake_on_request"`
}

// sessionLife is the longest session Daytona gives on every plan.
const sessionLife = 24 * time.Hour

func lifecyclePolicy() lifecycle {
	return lifecycle{TimeoutSeconds: int(sessionLife / time.Second), OnTimeout: "pause", IdleExpirySeconds: -1}
}

type createSandbox struct {
	IdempotencyKey string            `json:"idempotency_key"`
	Name           string            `json:"name"`
	Image          string            `json:"image,omitempty"`
	RegionID       string            `json:"region_id"`
	Labels         map[string]string `json:"labels"`
	User           string            `json:"user"`
	Persistent     bool              `json:"persistent"`
	CPU            float64           `json:"cpu"`
	CoresMax       float64           `json:"cores_max"`
	MemoryMiB      uint64            `json:"memory_mib"`
	MemoryMaxMiB   uint64            `json:"memory_max_mib"`
	WaitSeconds    int               `json:"wait_seconds"`
	Lifecycle      lifecycle         `json:"lifecycle_policy"`
}

// create makes a sandbox. Its idempotency key makes a repeat of a create
// whose answer was lost answer the sandbox the first one made.
func (a *api) create(ctx context.Context, body createSandbox) (sandbox, error) {
	body.IdempotencyKey = rand.Text()
	var sb sandbox
	err := repeat(ctx, func() error { return a.call(ctx, http.MethodPost, "/sandboxes", nil, body, &sb) })
	return sb, err
}

// fork copies a sandbox's disk, and not its memory, into a new one, which is
// stopped where the source is. Daytona gives it none of the source's labels.
func (a *api) fork(ctx context.Context, id, name string) (sandbox, error) {
	body := map[string]any{"name": name, "memory": false, "idempotency_key": rand.Text()}
	var sb sandbox
	err := repeat(ctx, func() error { return a.call(ctx, http.MethodPost, sandboxPath(id, "fork"), nil, body, &sb) })
	return sb, err
}

func sandboxPath(id string, rest ...string) string {
	return strings.Join(append([]string{"/sandboxes", url.PathEscape(id)}, rest...), "/")
}

func (a *api) setLabels(ctx context.Context, id string, labels map[string]string) error {
	return repeat(ctx, func() error {
		return a.call(ctx, http.MethodPut, sandboxPath(id, "labels"), nil, map[string]any{"labels": labels}, nil)
	})
}

func (a *api) sandbox(ctx context.Context, id string) (sandbox, error) {
	var sb sandbox
	err := a.get(ctx, sandboxPath(id), nil, &sb)
	return sb, err
}

// search lists every sandbox of the project in the driver's region that a
// filter matches: in a group of places, in any of them. Daytona answers it
// from an index that can lag what it lists.
func (a *api) search(ctx context.Context, filter url.Values) ([]sandbox, error) {
	q := url.Values{"limit": {"200"}, "region_ids": {a.region}}
	maps.Copy(q, filter)
	var all []sandbox
	seen := map[string]bool{}
	for {
		var page struct {
			Sandboxes []sandbox `json:"sandboxes"`
			Next      string    `json:"next_cursor"`
		}
		if err := a.get(ctx, "/sandboxes/search", q, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Sandboxes...)
		if page.Next == "" {
			return all, nil
		}
		if seen[page.Next] {
			return nil, errors.New("daytona: a listing of sandboxes answered the same cursor twice")
		}
		seen[page.Next] = true
		q.Set("cursor", page.Next)
	}
}

// act asks a sandbox's change of state: start, stop, pause, resume or
// restart. Daytona accepts it, and the state follows. It is not repeated: a
// second ask is refused as a conflict, so the caller reads the state.
func (a *api) act(ctx context.Context, id, action string) error {
	return a.call(ctx, http.MethodPost, sandboxPath(id, action), nil, nil, nil)
}

// deleteSandbox asks for a sandbox's delete, in any state. Asking again is
// answered as the first ask was.
func (a *api) deleteSandbox(ctx context.Context, id string) error {
	err := repeat(ctx, func() error { return a.call(ctx, http.MethodDelete, sandboxPath(id), nil, nil, nil) })
	if isNotFound(err) {
		return nil
	}
	return err
}

func (a *api) setLifecycle(ctx context.Context, id string) error {
	return repeat(ctx, func() error {
		return a.call(ctx, http.MethodPatch, sandboxPath(id, "lifecycle-policy"), nil, lifecyclePolicy(), nil)
	})
}

// networkRules are a sandbox's outbound rules.
type networkRules struct {
	BlockAll     bool     `json:"block_all,omitempty"`
	AllowCIDRs   []string `json:"allow_cidrs,omitempty"`
	AllowDomains []string `json:"allow_domains,omitempty"`
}

// networkPolicy is the rules a sandbox is meant to have (Desired, nil for
// none ever set) and whether its running guest has them.
type networkPolicy struct {
	Desired         *networkRules `json:"desired"`
	DesiredRevision int           `json:"desired_revision"`
	AppliedRevision *int          `json:"applied_revision"`
	Status          string        `json:"status"`
	Error           string        `json:"error"`
}

func (a *api) network(ctx context.Context, id string) (networkPolicy, error) {
	var p networkPolicy
	err := a.get(ctx, sandboxPath(id, "network-policy"), nil, &p)
	return p, err
}

// setNetwork replaces a sandbox's rules, if they are still the revision the
// caller read.
func (a *api) setNetwork(ctx context.Context, id string, revision int, rules networkRules) (networkPolicy, error) {
	var p networkPolicy
	header := http.Header{"If-Match": {strconv.Quote("np-" + strconv.Itoa(revision))}}
	err := a.do(ctx, http.MethodPut, sandboxPath(id, "network-policy"), nil, header, rules, &p)
	return p, err
}

// signedURL is a URL that opens one port of a sandbox until it expires, its
// token in its hostname.
type signedURL struct {
	URL     string    `json:"url"`
	Token   string    `json:"token"`
	Expires time.Time `json:"expires_at"`
}

func (a *api) signURL(ctx context.Context, id string, port int, life time.Duration) (signedURL, error) {
	var u signedURL
	body := map[string]int{"expires_in_seconds": int(life / time.Second)}
	err := a.call(ctx, http.MethodPost, sandboxPath(id, "ports", strconv.Itoa(port), "signed-preview-urls"), nil, body, &u)
	return u, err
}

// revokeURLs revokes every signed URL of a sandbox: Daytona revokes none
// alone.
func (a *api) revokeURLs(ctx context.Context, id string) error {
	return repeat(ctx, func() error {
		return a.call(ctx, http.MethodPost, sandboxPath(id, "signed-preview-urls", "revoke"), nil, nil, nil)
	})
}

// region is a place Daytona runs sandboxes, or a group of them.
type region struct {
	ID        string   `json:"id"`
	Available bool     `json:"available"`
	Parents   []string `json:"parent_region_ids"`
}

func (a *api) regions(ctx context.Context) ([]region, error) {
	var out struct {
		Regions []region `json:"regions"`
	}
	err := a.get(ctx, "/regions", nil, &out)
	return out.Regions, err
}

// image is an image of the project's.
type image struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

// importImage has Daytona pull a public OCI image into the project, with no
// name, in the place region, and waits until it is ready. Daytona deletes it
// once imageLife has passed with no sandbox made from it, and keeps one a
// sandbox still uses; Destroy deletes it sooner.
func (a *api) importImage(ctx context.Context, ref, region string, made func(id string)) (string, error) {
	var img image
	// With no idempotency key, a repeat of a lost answer could leave an image
	// behind, which expires.
	err := repeat(ctx, func() error {
		return a.call(ctx, http.MethodPost, "/images", nil, map[string]any{
			"source": map[string]string{"type": "registry", "ref": ref}, "region_id": region,
			"idle_expiry_seconds": int(imageLife / time.Second),
		}, &img)
	})
	if err != nil {
		return "", err
	}
	made(img.ID)
	ctx, cancel := context.WithTimeout(ctx, imageLimit)
	defer cancel()
	for {
		switch img.Status {
		case "ready":
			return img.ID, nil
		case "failed":
			return "", fmt.Errorf("daytona: it could not import the image: %s (is it public, and for this architecture?)", img.Error)
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("daytona: the import of the image is still %s: %w", img.Status, ctx.Err())
		case <-time.After(pollEvery):
		}
		if err := a.get(ctx, "/images/"+url.PathEscape(img.ID), nil, &img); err != nil {
			return "", err
		}
	}
}

const (
	imageLife = time.Hour
	// imageLimit bounds an import: debian:13 took two seconds.
	imageLimit = 15 * time.Minute
)

func (a *api) deleteImage(ctx context.Context, id string) error {
	err := repeat(ctx, func() error { return a.call(ctx, http.MethodDelete, "/images/"+url.PathEscape(id), nil, nil, nil) })
	if isNotFound(err) {
		return nil
	}
	return err
}

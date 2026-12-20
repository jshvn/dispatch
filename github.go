package main

// The GitHub App's side: sign a JWT, find the App's installation on the account, mint an
// installation token, read a workflow's last run, dispatch a workflow. No SDK, four requests.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// backoff is the wait before each retry of a transient failure: three retries, 70 s in all.
// A retry whose wait would pass the context's deadline is not made.
var backoff = []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second}

// StatusError is GitHub answering with something other than 2xx.
type StatusError struct {
	Status int
	Msg    string
}

func (e *StatusError) Error() string { return e.Msg }

// retryable is a failure another attempt may clear. Any other 4xx is a refusal no retry can
// change: a missing workflow file, an App without the permission, no installation.
//
// A request that starts a run (safe false) is retried only when GitHub cannot have acted on
// it: the connection never opened, or GitHub turned it away unread (408, 429). A 5xx or a
// timeout can follow a dispatch GitHub already accepted, and a retry would be a second run.
func retryable(err error, safe bool) bool {
	var s *StatusError
	if errors.As(err, &s) {
		return s.Status == 408 || s.Status == 429 || s.Status >= 500 && safe
	}
	var op *net.OpError
	return safe || errors.As(err, &op) && op.Op == "dial"
}

// ParseKey reads the App's private key. GitHub issues PKCS#1; PKCS#8 is accepted too, so a
// converted key still works.
func ParseKey(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("private key: no PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("private key: neither PKCS#1 nor PKCS#8: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("private key: %T, not RSA", k)
	}
	return rk, nil
}

// AppJWT signs a short-lived App JWT. Backdated 60 s because GitHub rejects a future iat,
// and 9 minutes long against GitHub's 10-minute ceiling.
func AppJWT(appID string, key *rsa.PrivateKey, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	iat := now.Unix() - 60
	claims, err := json.Marshal(map[string]any{"iat": iat, "exp": iat + 540, "iss": appID})
	if err != nil {
		return "", err
	}
	signed := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signed + "." + enc.EncodeToString(sig), nil
}

// GitHub dispatches workflows as the App. Prepare mints one installation token and keeps it
// in memory only.
type GitHub struct {
	API   string // https://api.github.com
	AppID string
	Owner string // the user account holding the one installation this App has
	Key   *rsa.PrivateKey
	HTTP  *http.Client
	Sleep func(time.Duration)
	Now   func() time.Time

	token string
}

// Prepare mints the installation token, once per process.
func (g *GitHub) Prepare(ctx context.Context) error {
	if g.token != "" {
		return nil
	}
	tok, err := g.mint(ctx)
	if err != nil {
		return fmt.Errorf("installation token: %w", err)
	}
	g.token = tok
	return nil
}

func (g *GitHub) Dispatch(ctx context.Context, repo, file string) error {
	if err := g.Prepare(ctx); err != nil {
		return err
	}
	_, err := g.call(ctx, "POST", "/repos/"+repo+"/actions/workflows/"+file+"/dispatches", g.token,
		[]byte(`{"ref":"main","inputs":{}}`), false)
	return err
}

// lastRunPage is how many runs LastRun asks for. GitHub sends the newest first, though its
// documentation does not promise an order; taking the newest of the page keeps a shuffle
// within it harmless.
const lastRunPage = 5

// LastRun is when GitHub created the workflow's newest run that a workflow_dispatch started,
// found false when it has none. A workflow with no runs fires at once, so anything short of
// a whole answer is an error: no count, no list, a count the list contradicts, a run with
// no time.
//
// One request, no retry: the next tick asks again, and a request that gets no answer must
// not spend the tick's time.
func (g *GitHub) LastRun(ctx context.Context, repo, file string) (time.Time, bool, error) {
	if err := g.Prepare(ctx); err != nil {
		return time.Time{}, false, err
	}
	path := fmt.Sprintf("/repos/%s/actions/workflows/%s/runs?event=workflow_dispatch&per_page=%d", repo, file, lastRunPage)
	b, err := g.once(ctx, "GET", path, g.token, nil)
	if err != nil {
		return time.Time{}, false, err
	}
	var page struct {
		Total *int `json:"total_count"`
		Runs  *[]struct {
			CreatedAt time.Time `json:"created_at"`
		} `json:"workflow_runs"`
	}
	bad := fmt.Errorf("runs of %s/%s: no full list of runs in %.200s", repo, file, b)
	if err := json.Unmarshal(b, &page); err != nil || page.Total == nil || page.Runs == nil {
		return time.Time{}, false, bad
	}
	if (*page.Total > 0) != (len(*page.Runs) > 0) {
		return time.Time{}, false, bad
	}
	var last time.Time
	for _, r := range *page.Runs {
		if r.CreatedAt.IsZero() {
			return time.Time{}, false, bad
		}
		if r.CreatedAt.After(last) {
			last = r.CreatedAt
		}
	}
	return last, !last.IsZero(), nil
}

func (g *GitHub) mint(ctx context.Context) (string, error) {
	jwt, err := AppJWT(g.AppID, g.Key, g.Now())
	if err != nil {
		return "", err
	}
	b, err := g.call(ctx, "GET", "/users/"+g.Owner+"/installation", jwt, nil, true)
	if err != nil {
		return "", err
	}
	var inst struct{ ID int64 }
	if err := json.Unmarshal(b, &inst); err != nil || inst.ID == 0 {
		return "", fmt.Errorf("installation for %s: no id in %.200s", g.Owner, b)
	}
	b, err = g.call(ctx, "POST", fmt.Sprintf("/app/installations/%d/access_tokens", inst.ID), jwt, nil, true)
	if err != nil {
		return "", err
	}
	var tok struct{ Token string }
	if err := json.Unmarshal(b, &tok); err != nil || tok.Token == "" {
		return "", errors.New("access token: none in the response")
	}
	return tok.Token, nil
}

// call sends one request, retrying transient failures after each backoff step. safe says a
// repeat has no effect beyond the first; see retryable.
func (g *GitHub) call(ctx context.Context, method, path, auth string, body []byte, safe bool) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		b, err := g.once(ctx, method, path, auth, body)
		if err == nil || !retryable(err, safe) || attempt == len(backoff) || ctx.Err() != nil {
			return b, err
		}
		if dl, ok := ctx.Deadline(); ok && g.Now().Add(backoff[attempt]).After(dl) {
			return b, err
		}
		g.Sleep(backoff[attempt])
	}
}

func (g *GitHub) once(ctx context.Context, method, path, auth string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, g.API+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+auth)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "jshvn-dispatch")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := g.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode/100 != 2 {
		return nil, &StatusError{res.StatusCode, fmt.Sprintf("%s %s: %d %.500s", method, path, res.StatusCode, b)}
	}
	return b, nil
}

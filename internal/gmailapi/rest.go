package gmailapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// apiError is a non-2xx reply from Google. Status is the HTTP code.
type apiError struct {
	Status int
	Msg    string
	// RateLimited is true for 429 and for a 403 whose reason is a quota (rateLimitExceeded, userRateLimitExceeded).
	// A 403 without such a reason is a permission problem: waiting does not fix it.
	RateLimited bool
	RetryAfter  time.Duration // from the Retry-After header; 0 when Google sent none
}

func (e *apiError) Error() string { return fmt.Sprintf("Google API error %d: %s", e.Status, e.Msg) }

func isStatus(err error, code int) bool {
	var a *apiError
	return errors.As(err, &a) && a.Status == code
}

func isRateLimit(err error) bool {
	var a *apiError
	return errors.As(err, &a) && a.RateLimited
}

func isServerError(err error) bool {
	var a *apiError
	return errors.As(err, &a) && a.Status >= 500
}

var quotaReasons = map[string]bool{"ratelimitexceeded": true, "userratelimitexceeded": true, "rate_limit_exceeded": true, "quotaexceeded": true, "dailylimitexceeded": true}

// parseAPIError reads Google's error body. Both formats are in use: {"error":{"errors":[{"reason":…}]}} from
// Gmail and {"error":{"status":…,"details":[{"reason":…}]}} from Pub/Sub.
func parseAPIError(status int, hdr http.Header, body []byte) *apiError {
	var g struct {
		Error struct {
			Message, Status string
			Errors          []struct{ Reason string }
			Details         []struct{ Reason string }
		} `json:"error"`
	}
	json.Unmarshal(body, &g)
	e := &apiError{Status: status, Msg: strings.TrimSpace(g.Error.Status + " " + g.Error.Message)}
	switch status {
	case 429:
		e.RateLimited = true
	case 403:
		for _, x := range g.Error.Errors {
			e.RateLimited = e.RateLimited || quotaReasons[strings.ToLower(x.Reason)]
		}
		for _, x := range g.Error.Details {
			e.RateLimited = e.RateLimited || quotaReasons[strings.ToLower(x.Reason)]
		}
		e.RateLimited = e.RateLimited || g.Error.Status == "RESOURCE_EXHAUSTED"
	}
	if ra := strings.TrimSpace(hdr.Get("Retry-After")); ra != "" {
		if n, err := strconv.ParseFloat(ra, 64); err == nil && n >= 0 {
			e.RetryAfter = time.Duration(n * float64(time.Second))
		} else if t, err := http.ParseTime(ra); err == nil {
			e.RetryAfter = max(time.Until(t), 0)
		}
	}
	return e
}

func call(ctx context.Context, tok, method, u string, in, out any, timeout time.Duration) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the full URL adds nothing and a query can hold a search string
		}
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		return parseAPIError(res.StatusCode, res.Header, b)
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// Quota backoff. A rate-limited call is tried again after Google's Retry-After, or after 1, 2, 4 and 8 seconds.
// No single wait is longer than backoffMax. After backoffTries the error goes to the caller, whose own loop waits longer.
var (
	backoffBase  = time.Second
	backoffMax   = 2 * time.Minute
	backoffTries = 4
)

// do adds the access token, refreshes it once on a 401, and waits and tries again on a quota error.
func do(ctx context.Context, cfg Config, sec Secrets, method, u string, in, out any, timeout time.Duration) error {
	refreshed := false
	for try := 0; ; try++ {
		tok, err := accessToken(ctx, cfg, sec, false)
		if err != nil {
			return err
		}
		err = call(ctx, tok, method, u, in, out, timeout)
		if isStatus(err, 401) && !refreshed {
			refreshed = true
			if _, err = accessToken(ctx, cfg, sec, true); err != nil {
				return err
			}
			try--
			continue
		}
		var a *apiError
		if !errors.As(err, &a) || !a.RateLimited || try >= backoffTries {
			return err
		}
		wait := a.RetryAfter
		if wait <= 0 {
			wait = backoffBase << try
		}
		wait = min(wait, backoffMax)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

const apiTimeout = 30 * time.Second

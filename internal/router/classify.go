package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// failure describes how one failed upstream attempt should be handled.
type failure struct {
	status      int           // upstream HTTP status, 0 for network errors
	reason      string        // rate_limit, transient, model_not_found, auth, bad_request, invalid_response
	code        string        // upstream error code, when provided
	message     string        // sanitized upstream message, safe to show clients
	fallback    bool          // try the next route/key
	disableKey  bool          // 401/403: stop using this key until reload
	rateLimited bool          // counts toward an all-rate-limited 429 reply
	cooldown    time.Duration // how long this route+key rests
	retryAfter  time.Duration // provider-supplied wait, when known
}

// upstreamError is the common OpenAI-style error envelope.
type upstreamError struct {
	Error *struct {
		Message string          `json:"message"`
		Type    string          `json:"type"`
		Code    json.RawMessage `json:"code"`
	} `json:"error"`
	Message string `json:"message"`
}

// parseUpstreamError extracts message and code from an error body. It returns
// empty strings when the body is not a recognizable error envelope.
func parseUpstreamError(body []byte) (message, code string) {
	var e upstreamError
	if err := json.Unmarshal(body, &e); err != nil {
		return "", ""
	}
	if e.Error != nil {
		message = e.Error.Message
		if len(e.Error.Code) > 0 {
			var s string
			if err := json.Unmarshal(e.Error.Code, &s); err == nil {
				code = s
			} else {
				code = string(e.Error.Code)
			}
		}
		if code == "" {
			code = e.Error.Type
		}
	}
	if message == "" {
		message = e.Message
	}
	return message, code
}

// sanitizeMessage makes an upstream message safe to return and log: any API
// key echoed back by a provider is redacted and the text is truncated.
func sanitizeMessage(message string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
	}
	message = strings.TrimSpace(message)
	const maxLen = 300
	if len(message) > maxLen {
		message = message[:maxLen] + "..."
	}
	return message
}

func isModelNotFound(status int, code, message string) bool {
	if status == http.StatusNotFound {
		return true
	}
	haystack := strings.ToLower(code + " " + message)
	return strings.Contains(haystack, "model_not_found") ||
		strings.Contains(haystack, "model not found") ||
		strings.Contains(haystack, "model does not exist") ||
		strings.Contains(haystack, "no such model")
}

// maxRetryAfter caps any provider-supplied wait. A hostile or broken
// provider must not park a route for hours, and absurd values must be
// capped before they can overflow time.Duration.
const maxRetryAfter = 15 * time.Minute

// parseRetryAfter reads a Retry-After header in seconds or HTTP-date form,
// capped at maxRetryAfter.
func parseRetryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(header); err == nil {
		if seconds < 0 {
			return 0
		}
		// Cap in seconds before multiplying: time.Duration(seconds) *
		// time.Second overflows for huge values and wraps negative.
		if seconds > int(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(header); err == nil {
		if d := when.Sub(now); d > 0 {
			if d > maxRetryAfter {
				return maxRetryAfter
			}
			return d
		}
	}
	return 0
}

// backoff returns base * 2^consecFails capped at cap, with +/-20% jitter.
// rand01 supplies randomness in [0,1) and is injectable for tests.
func backoff(base, cap time.Duration, consecFails int, rand01 func() float64) time.Duration {
	d := base
	for i := 0; i < consecFails && d < cap; i++ {
		d *= 2
	}
	if d > cap {
		d = cap
	}
	jitter := 0.8 + 0.4*rand01()
	d = time.Duration(float64(d) * jitter)
	if d > cap {
		// Jitter spreads retries; it must not push a capped cooldown past
		// its cap (429 <= 15m, transient <= 5m).
		d = cap
	}
	return d
}

// classifyHTTP decides what a non-2xx upstream response means for routing.
//
//   - 429: rate limited, temporary. Cooldown follows Retry-After when given,
//     capped at 15 minutes so a hostile or broken provider cannot park a
//     route for hours.
//   - 404 / model-not-found (any status with a clear message): this route is
//     wrong; long cooldown. Checked before auth so a good key is not
//     disabled over a wrong model name.
//   - 401/403/402: the key is dead or out of balance; disable it until its
//     value changes, and try another key/route.
//   - 400/422 (other): the request itself is bad; never fallback, the next
//     provider would reject it too.
//   - 3xx (redirects are never followed), 408/409/425/5xx and anything else:
//     transient, fallback with cooldown.
func classifyHTTP(status int, header http.Header, body []byte, secrets []string, consecFails int, now time.Time, rand01 func() float64) failure {
	rawMessage, code := parseUpstreamError(body)
	message := sanitizeMessage(rawMessage, secrets)
	if message == "" {
		message = fmt.Sprintf("upstream returned HTTP %d", status)
	}
	f := failure{status: status, code: code, message: message, fallback: true}

	switch {
	case (status == 400 || status == 403 || status == 429) && isQuotaExhausted(code, rawMessage):
		// Free-tier/quota/sign-up walls often arrive as 400/403; they are
		// not the client's fault and not a dead key — rest the route long
		// and fall back (the old dsh gap: cooldown stayed 0, dashboard
		// looked healthy while the route was unusable).
		f.reason = "quota_exhausted"
		f.rateLimited = true
		f.cooldown = 15 * time.Minute
		f.retryAfter = f.cooldown
	case status == http.StatusTooManyRequests:
		f.reason = "rate_limit"
		f.rateLimited = true
		f.retryAfter = parseRetryAfter(header.Get("Retry-After"), now)
		if f.retryAfter > 15*time.Minute {
			f.retryAfter = 15 * time.Minute
		}
		if f.retryAfter > 0 {
			f.cooldown = f.retryAfter
		} else {
			f.cooldown = backoff(60*time.Second, 15*time.Minute, consecFails, rand01)
			f.retryAfter = f.cooldown
		}
	case isModelNotFound(status, code, rawMessage):
		f.reason = "model_not_found"
		f.cooldown = time.Hour
	case status == http.StatusUnauthorized || status == http.StatusForbidden ||
		status == http.StatusPaymentRequired:
		f.reason = "auth"
		f.disableKey = true
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		f.reason = "bad_request"
		f.fallback = false
	default:
		f.reason = "transient"
		f.cooldown = backoff(10*time.Second, 5*time.Minute, consecFails, rand01)
	}
	return f
}

// classifyNetwork handles connection errors and timeouts: always transient,
// always worth trying the next route. The message is deliberately generic:
// raw network errors can embed URLs and proxy details that clients and logs
// do not need.
func classifyNetwork(err error, consecFails int, rand01 func() float64) failure {
	message := "upstream connection failed"
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		message = "upstream timed out"
	}
	return failure{
		reason:   "transient",
		message:  message,
		fallback: true,
		cooldown: backoff(10*time.Second, 5*time.Minute, consecFails, rand01),
	}
}

// classifyInvalidResponse handles HTTP 200 replies that are not usable chat
// completions (broken JSON, an error envelope, or no choices). Some gateways
// hide failures inside 200s; treating them as success would poison clients.
func classifyInvalidResponse(detail string, consecFails int, rand01 func() float64) failure {
	return failure{
		status:   http.StatusOK,
		reason:   "invalid_response",
		message:  detail,
		fallback: true,
		cooldown: backoff(10*time.Second, 5*time.Minute, consecFails, rand01),
	}
}

func isQuotaExhausted(code, message string) bool {
	haystack := strings.ToLower(code + " " + message)
	for _, needle := range []string{
		"quota", "insufficient credit", "insufficient balance", "out of credit",
		"credits exhausted", "sign up", "signup", "free tier", "billing",
		"payment required to continue", "upgrade your plan",
	} {
		if strings.Contains(haystack, needle) {
			return true
		}
	}
	return false
}

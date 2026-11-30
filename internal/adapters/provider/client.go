package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

const (
	// endpointPath is the only provider endpoint (spec §5.3).
	endpointPath = "provider/v1/execute"

	// maxResponseBytes caps how much of the provider answer is read.
	maxResponseBytes = 64 << 10

	// retryBackoff is the base wait before the connection retry; the actual
	// wait is retryBackoff/2 plus a jitter in [0, retryBackoff), ≈ 50 ms.
	retryBackoff = 50 * time.Millisecond

	// maxRetryWait bounds that wait: retryBackoff/2 + retryBackoff = 75 ms.
	maxRetryWait = retryBackoff/2 + retryBackoff
)

// DialTimeout bounds establishing the TCP connection (DNS included). It is
// fixed and must stay below the per-attempt timeout, so a provider that
// cannot be reached fails as a dial error (safe to retry), not as a timeout.
const DialTimeout = time.Second

// WorstCase is the longest an Execute call can take with the given
// per-attempt timeout and retries. Only a dial error is retried, so each
// retried attempt ended within DialTimeout (or timeout, if shorter) and was
// followed by at most maxRetryWait; the last attempt, which also reads the
// answer, is bounded by timeout.
func WorstCase(timeout time.Duration, maxRetries int) time.Duration {
	return time.Duration(maxRetries)*(min(DialTimeout, timeout)+maxRetryWait) + timeout
}

// Errors for answers that are not a confirmed approval or rejection. They are
// always wrapped in an *application.InvalidResponseError.
var (
	errBodyTooLarge     = fmt.Errorf("response body larger than %d bytes", maxResponseBytes)
	errUnexpectedStatus = errors.New("unexpected HTTP status")
	errContradiction    = errors.New("HTTP status contradicts the body status")
	errUnknownStatus    = errors.New("unknown body status")
	errIncomplete       = errors.New("incomplete answer")
	errInvalidUTF8      = errors.New("response body is not valid UTF-8")
	errInvalidText      = errors.New("field is not a valid identifier")
)

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Config configures the provider client.
type Config struct {
	// BaseURL is the provider base URL, e.g. http://wiremock:8080 (required).
	BaseURL string
	// Timeout bounds each attempt, connection included (PROVIDER_TIMEOUT).
	Timeout time.Duration
	// MaxRetries is how many times a connection error is retried
	// (PROVIDER_MAX_RETRIES). No other error is ever retried.
	MaxRetries int
	// Logger receives warnings about accepted but imperfect answers.
	// Nil discards them.
	Logger *slog.Logger
}

// Client is the HTTP implementation of application.ProviderGateway. It
// classifies every answer and transport error with the matrix of spec §6.3.
type Client struct {
	http       *http.Client
	endpoint   string
	timeout    time.Duration
	maxRetries int
	logger     *slog.Logger

	// Test seams: how the client waits before a retry and draws its jitter.
	sleep  func(ctx context.Context, d time.Duration) error
	jitter func(limit time.Duration) time.Duration
}

// NewClient validates cfg and builds a Client that dials with a fixed 1 s
// connection timeout.
func NewClient(cfg Config) (*Client, error) {
	return newClient(cfg, (&net.Dialer{Timeout: DialTimeout}).DialContext)
}

func newClient(cfg Config, dial dialFunc) (*Client, error) {
	base, err := url.Parse(cfg.BaseURL)
	switch {
	case err != nil:
		return nil, fmt.Errorf("provider base URL: %w", err)
	case base.Scheme != "http" && base.Scheme != "https", base.Host == "":
		return nil, fmt.Errorf("provider base URL %q must be an absolute http(s) URL", cfg.BaseURL)
	case base.RawQuery != "" || base.Fragment != "":
		return nil, fmt.Errorf("provider base URL %q must not have a query or fragment", cfg.BaseURL)
	case cfg.Timeout <= 0:
		return nil, errors.New("provider timeout must be positive")
	case cfg.MaxRetries < 0:
		return nil, errors.New("provider max retries must not be negative")
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	transport := &http.Transport{
		// Proxy is left nil on purpose: the provider is called directly, so
		// a stray HTTP_PROXY cannot change how errors are classified.
		DialContext:         dial,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     90 * time.Second,
	}

	return &Client{
		http: &http.Client{
			Transport: transport,
			// A 302 would turn the POST into a GET; a 3xx is P-09 instead.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		endpoint:   base.JoinPath(endpointPath).String(),
		timeout:    cfg.Timeout,
		maxRetries: cfg.MaxRetries,
		logger:     logger,
		sleep:      sleepContext,
		jitter:     randomJitter,
	}, nil
}

// wireRequest is the provider request body: exactly these four fields.
type wireRequest struct {
	AccountID string       `json:"accountId"`
	Type      string       `json:"type"`
	Amount    domain.Money `json:"amount"`
	Currency  string       `json:"currency"`
}

// Execute sends req to the provider. Only a dial error, which proves the
// request never left, is retried: the provider has no idempotency key, so
// retrying anything else could move the money twice.
func (c *Client) Execute(ctx context.Context, req application.ProviderRequest) (application.ProviderResult, error) {
	res, _, err := c.exchange(ctx, req)
	return res, err
}

// exchange is Execute plus the HTTP status of the last attempt's complete
// answer, or 0 when none was read (transport error). The Breaker needs it:
// the same result counts differently with a 4xx or a 5xx (spec §6.3).
func (c *Client) exchange(ctx context.Context, req application.ProviderRequest) (application.ProviderResult, int, error) {
	body, err := json.Marshal(wireRequest{
		AccountID: req.AccountID,
		Type:      string(req.Type),
		Amount:    req.Amount,
		Currency:  req.Currency,
	})
	if err != nil {
		// Nothing was sent.
		return application.ProviderResult{}, 0, fmt.Errorf("%w: encode request: %w", application.ErrProviderUnavailable, err)
	}

	for retry := 0; ; retry++ {
		res, status, err := c.attempt(ctx, body)
		if err == nil || !isDialError(err) || retry == c.maxRetries {
			return res, status, err
		}
		wait := retryBackoff/2 + c.jitter(retryBackoff)
		if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
			return application.ProviderResult{}, status, err
		}
	}
}

// attempt performs one HTTP exchange bounded by the per-attempt timeout. The
// status is that of a complete answer, or 0 if the exchange broke before one
// was read.
func (c *Client) attempt(ctx context.Context, body []byte) (application.ProviderResult, int, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return application.ProviderResult{}, 0, fmt.Errorf("%w: build request: %w", application.ErrProviderUnavailable, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return application.ProviderResult{}, 0, classifyTransportError(err)
	}
	defer resp.Body.Close()

	// 1xx (only 101 reaches here) and 3xx are never valid: classify them
	// without reading a body that may never end.
	if !isSuccess(resp.StatusCode) && !isFailure(resp.StatusCode) {
		return application.ProviderResult{}, resp.StatusCode, &application.InvalidResponseError{
			Err: fmt.Errorf("%w %d", errUnexpectedStatus, resp.StatusCode),
		}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		// The answer broke mid-body (P-10/P-11): there is no complete answer.
		return application.ProviderResult{}, 0, classifyTransportError(err)
	}
	if len(raw) > maxResponseBytes {
		return application.ProviderResult{}, resp.StatusCode, &application.InvalidResponseError{Err: errBodyTooLarge}
	}
	res, err := c.interpret(resp.StatusCode, raw)
	return res, resp.StatusCode, err
}

// classifyTransportError applies the order of spec §6.3. It matters: a
// connect timeout is also a timeout, but it proves the request never left.
//  1. The connection could not be established → unavailable (FAILED), the
//     only error that is retried.
//  2. A timeout once connected → timeout (UNKNOWN).
//  3. Anything else (reset, EOF, TLS, garbage) → invalid response (UNKNOWN):
//     the request may already have been written.
func classifyTransportError(err error) error {
	if isDialError(err) {
		return fmt.Errorf("%w: %w", application.ErrProviderUnavailable, err)
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return fmt.Errorf("%w: %w", application.ErrProviderTimeout, err)
	}
	return &application.InvalidResponseError{Err: err}
}

// isDialError reports whether err comes from establishing the TCP connection
// (DNS included): the only error that proves nothing was sent and that a
// retry may fix.
func isDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// wireResponse holds both provider bodies. balance and executedAt are kept
// raw so a bad value in them does not hide the transactionId (logged for
// reconciliation, spec §6.3). Unknown fields are ignored on purpose: the
// provider may add fields without breaking us.
type wireResponse struct {
	Status        string          `json:"status"`
	TransactionID string          `json:"transactionId"`
	Balance       json.RawMessage `json:"balance"`
	ExecutedAt    json.RawMessage `json:"executedAt"`
	Code          string          `json:"code"`
	Message       string          `json:"message"`
}

const (
	statusApproved = "APPROVED"
	statusRejected = "REJECTED"
)

// interpret turns a 2xx/4xx/5xx answer into a result or an invalid-response
// error (spec §6.2, rows P-01…P-08).
func (c *Client) interpret(code int, raw []byte) (application.ProviderResult, error) {
	// Checked before decoding: encoding/json would silently replace invalid
	// UTF-8 with U+FFFD, and we would store text the provider never sent.
	if !utf8.Valid(raw) {
		return application.ProviderResult{}, &application.InvalidResponseError{Err: errInvalidUTF8}
	}
	var body wireResponse
	if err := json.Unmarshal(raw, &body); err != nil {
		return application.ProviderResult{}, &application.InvalidResponseError{Err: fmt.Errorf("decode body: %w", err)}
	}

	switch {
	case body.Status == statusApproved && isSuccess(code):
		return c.approval(body)
	case body.Status == statusRejected && isFailure(code):
		return c.rejection(body)
	case body.Status == statusApproved, body.Status == statusRejected:
		// P-03 (2xx + REJECTED) and P-07 (4xx/5xx + APPROVED).
		return application.ProviderResult{}, &application.InvalidResponseError{
			ProviderTransactionID: body.TransactionID,
			Err:                   fmt.Errorf("%w: HTTP %d with %s", errContradiction, code, body.Status),
		}
	default:
		return application.ProviderResult{}, &application.InvalidResponseError{
			Err: fmt.Errorf("%w %q with HTTP %d", errUnknownStatus, body.Status, code),
		}
	}
}

// approval validates an APPROVED body (P-01/P-02). executedAt is optional:
// the approval is already confirmed, so a bad value only logs a warning.
func (c *Client) approval(body wireResponse) (application.ProviderResult, error) {
	if body.TransactionID == "" {
		return application.ProviderResult{}, &application.InvalidResponseError{
			Err: fmt.Errorf("%w: approval without transactionId", errIncomplete),
		}
	}
	// From here on the provider id was read, so every rejection of the
	// answer keeps it for the reconciliation log (P-02).
	invalid := func(err error) (application.ProviderResult, error) {
		return application.ProviderResult{}, &application.InvalidResponseError{
			ProviderTransactionID: body.TransactionID,
			Err:                   err,
		}
	}
	// It is stored and used for reconciliation: a NUL or control character
	// makes it untrustworthy, and PostgreSQL could not store a NUL.
	if !domain.ValidIdentifier(body.TransactionID) {
		return invalid(fmt.Errorf("transactionId: %w", errInvalidText))
	}
	if len(body.Balance) == 0 {
		return invalid(fmt.Errorf("%w: approval without balance", errIncomplete))
	}
	balance, err := parseBalance(body.Balance)
	if err != nil {
		return invalid(fmt.Errorf("balance: %w", err))
	}

	executedAt, ok := parseExecutedAt(body.ExecutedAt)
	if !ok {
		c.logger.Warn("provider approval without a valid executedAt; storing null",
			slog.String("provider_transaction_id", body.TransactionID))
	}
	return application.ProviderResult{
		Outcome:       application.OutcomeApproved,
		TransactionID: body.TransactionID,
		Balance:       balance,
		ExecutedAt:    executedAt,
	}, nil
}

// rejection validates a REJECTED body (P-05/P-06/P-08). The code is opaque
// but must be a valid identifier. message is optional: an unstorable one is
// dropped with a warning, since the rejection itself is already confirmed.
func (c *Client) rejection(body wireResponse) (application.ProviderResult, error) {
	if body.Code == "" {
		return application.ProviderResult{}, &application.InvalidResponseError{
			Err: fmt.Errorf("%w: rejection without code", errIncomplete),
		}
	}
	if !domain.ValidIdentifier(body.Code) {
		return application.ProviderResult{}, &application.InvalidResponseError{
			Err: fmt.Errorf("code: %w", errInvalidText),
		}
	}
	message := body.Message
	if !domain.ValidText(message) {
		c.logger.Warn("provider rejection with an unstorable message; storing none",
			slog.String("provider_code", body.Code))
		message = ""
	}
	return application.ProviderResult{
		Outcome: application.OutcomeRejected,
		Code:    body.Code,
		Message: message,
	}, nil
}

// maxBalanceExponent bounds the exponent of a balance: any larger one cannot
// fit in int64 cents, and it keeps big.Rat from computing 10^huge.
const maxBalanceExponent = 30

// parseBalance reads the provider balance. Our API is strict, but here we are
// the reader of someone else's JSON: a provider that serialises doubles may
// write 1.0E7, and rejecting a confirmed approval over its notation would
// store it as UNKNOWN. The value must still be exact in cents and fit int64.
func parseBalance(raw json.RawMessage) (domain.Money, error) {
	s := string(raw)
	_, exp, hasExp := strings.Cut(strings.ToLower(s), "e")
	if !hasExp {
		return domain.ParseMoney(s)
	}
	// raw is one JSON value; only a number has an integer after its "e".
	if e, err := strconv.Atoi(exp); err != nil || e < -maxBalanceExponent || e > maxBalanceExponent {
		return 0, fmt.Errorf("%w: unsupported exponent", domain.ErrInvalidMoney)
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0, fmt.Errorf("%w: not a number", domain.ErrInvalidMoney)
	}
	cents := r.Mul(r, big.NewRat(100, 1))
	if !cents.IsInt() || !cents.Num().IsInt64() {
		return 0, fmt.Errorf("%w: not an exact amount of cents in range", domain.ErrInvalidMoney)
	}
	return domain.Money(cents.Num().Int64()), nil
}

// parseExecutedAt reads an RFC 3339 string as UTC. ok is false when it is
// missing, null, not a string or not RFC 3339.
func parseExecutedAt(raw json.RawMessage) (time.Time, bool) {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil || s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func isSuccess(code int) bool { return code >= 200 && code <= 299 }

func isFailure(code int) bool { return code >= 400 && code <= 599 }

func isClientError(code int) bool { return code >= 400 && code <= 499 }

// sleepContext waits d or until ctx ends, whichever comes first.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// randomJitter returns a random duration in [0, limit).
func randomJitter(limit time.Duration) time.Duration {
	return rand.N(limit) //nolint:gosec // G404: jitter only spreads retries; it needs no cryptographic randomness.
}

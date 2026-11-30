package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"time"
	"unicode/utf8"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

const (
	endpointPath     = "provider/v1/execute"
	maxResponseBytes = 64 << 10

	// The retry wait is retryBackoff/2 plus a jitter in [0, retryBackoff).
	retryBackoff = 50 * time.Millisecond
	maxRetryWait = retryBackoff/2 + retryBackoff
)

// DialTimeout bounds the TCP connection. It must stay below the per-attempt
// timeout so an unreachable provider fails as a dial error (safe to retry).
const DialTimeout = time.Second

// WorstCase is the longest an Execute call can take: each retried attempt
// is a dial error plus a wait, and the last one is bounded by timeout.
func WorstCase(timeout time.Duration, maxRetries int) time.Duration {
	return time.Duration(maxRetries)*(min(DialTimeout, timeout)+maxRetryWait) + timeout
}

var (
	errBodyTooLarge     = fmt.Errorf("response body larger than %d bytes", maxResponseBytes)
	errUnexpectedStatus = errors.New("unexpected HTTP status")
	errContradiction    = errors.New("HTTP status contradicts the body status")
	errUnknownStatus    = errors.New("unknown body status")
	errIncomplete       = errors.New("incomplete answer")
	errInvalidUTF8      = errors.New("response body is not valid UTF-8")
	errInvalidText      = errors.New("field is not storable text")
)

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Config configures the provider client.
type Config struct {
	BaseURL    string
	Timeout    time.Duration // per attempt
	MaxRetries int           // only connection errors are retried
	Logger     *slog.Logger  // nil discards
}

// Client is the HTTP application.ProviderGateway (matrix in spec §6.3).
type Client struct {
	http       *http.Client
	endpoint   string
	timeout    time.Duration
	maxRetries int
	logger     *slog.Logger

	sleep  func(ctx context.Context, d time.Duration) error
	jitter func(limit time.Duration) time.Duration
}

// NewClient validates cfg and builds a Client.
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
		// No proxy: a stray HTTP_PROXY must not change error classification.
		DialContext:         dial,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     90 * time.Second,
	}

	return &Client{
		http: &http.Client{
			Transport: transport,
			// A 302 would turn the POST into a GET.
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

// wireRequest has exactly the four fields of the challenge.
type wireRequest struct {
	AccountID string       `json:"accountId"`
	Type      string       `json:"type"`
	Amount    domain.Money `json:"amount"`
	Currency  string       `json:"currency"`
}

// Execute sends req to the provider. Only a dial error is retried: anything
// else may have reached the provider and could move the money twice.
func (c *Client) Execute(ctx context.Context, req application.ProviderRequest) (application.ProviderResult, error) {
	res, _, err := c.exchange(ctx, req)
	return res, err
}

// exchange also returns the HTTP status (0 if none was read) for the Breaker.
func (c *Client) exchange(ctx context.Context, req application.ProviderRequest) (application.ProviderResult, int, error) {
	body, err := json.Marshal(wireRequest{
		AccountID: req.AccountID,
		Type:      string(req.Type),
		Amount:    req.Amount,
		Currency:  req.Currency,
	})
	if err != nil {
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

	// 1xx/3xx are invalid; do not read a body that may never end.
	if !isSuccess(resp.StatusCode) && !isFailure(resp.StatusCode) {
		return application.ProviderResult{}, resp.StatusCode, invalidResponse(fmt.Errorf("%w %d", errUnexpectedStatus, resp.StatusCode))
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return application.ProviderResult{}, 0, classifyTransportError(err)
	}
	if len(raw) > maxResponseBytes {
		return application.ProviderResult{}, resp.StatusCode, invalidResponse(errBodyTooLarge)
	}
	res, err := c.interpret(resp.StatusCode, raw)
	return res, resp.StatusCode, err
}

// classifyTransportError checks connection → timeout → rest (spec §6.3).
// A dial timeout is a timeout too, but it proves nothing was sent.
func classifyTransportError(err error) error {
	if isDialError(err) {
		return fmt.Errorf("%w: %w", application.ErrProviderUnavailable, err)
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return fmt.Errorf("%w: %w", application.ErrProviderTimeout, err)
	}
	return invalidResponse(err)
}

func invalidResponse(err error) error {
	return fmt.Errorf("%w: %w", application.ErrProviderInvalidResponse, err)
}

func isDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// wireResponse holds both provider bodies; unknown fields are ignored.
// balance and executedAt stay raw so a stray value in a rejection is harmless.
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

func (c *Client) interpret(code int, raw []byte) (application.ProviderResult, error) {
	// encoding/json would silently replace invalid UTF-8 with U+FFFD.
	if !utf8.Valid(raw) {
		return application.ProviderResult{}, invalidResponse(errInvalidUTF8)
	}
	var body wireResponse
	if err := json.Unmarshal(raw, &body); err != nil {
		return application.ProviderResult{}, invalidResponse(fmt.Errorf("decode body: %w", err))
	}

	switch {
	case body.Status == statusApproved && isSuccess(code):
		return c.approval(body)
	case body.Status == statusRejected && isFailure(code):
		return c.rejection(body)
	case body.Status == statusApproved, body.Status == statusRejected:
		return application.ProviderResult{}, invalidResponse(fmt.Errorf("%w: HTTP %d with %s", errContradiction, code, body.Status))
	default:
		return application.ProviderResult{}, invalidResponse(fmt.Errorf("%w %q with HTTP %d", errUnknownStatus, body.Status, code))
	}
}

// approval validates an APPROVED body; a bad executedAt only logs a warning.
func (c *Client) approval(body wireResponse) (application.ProviderResult, error) {
	invalid := func(err error) (application.ProviderResult, error) {
		return application.ProviderResult{}, invalidResponse(err)
	}
	if body.TransactionID == "" {
		return invalid(fmt.Errorf("%w: approval without transactionId", errIncomplete))
	}
	// Stored after the money moved: PostgreSQL must accept it.
	if !domain.ValidText(body.TransactionID) {
		return invalid(fmt.Errorf("transactionId: %w", errInvalidText))
	}
	if len(body.Balance) == 0 {
		return invalid(fmt.Errorf("%w: approval without balance", errIncomplete))
	}
	balance, err := domain.ParseMoney(string(body.Balance))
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

// rejection validates a REJECTED body; an unstorable message is dropped.
func (c *Client) rejection(body wireResponse) (application.ProviderResult, error) {
	if body.Code == "" {
		return application.ProviderResult{}, invalidResponse(fmt.Errorf("%w: rejection without code", errIncomplete))
	}
	if !domain.ValidText(body.Code) {
		return application.ProviderResult{}, invalidResponse(fmt.Errorf("code: %w", errInvalidText))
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

func randomJitter(limit time.Duration) time.Duration {
	return rand.N(limit) //nolint:gosec // G404: jitter only spreads retries; it needs no cryptographic randomness.
}

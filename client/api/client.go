package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	defaultHTTPTimeout = 10 * time.Second
	maxResponseBytes   = 2 * 1024 * 1024
)

// APIError represents a structured error payload returned by the Termix REST API.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("api error (%d %s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("api error (%d): %s", e.StatusCode, e.Message)
}

// User mirrors the public user payload returned by auth endpoints.
type User struct {
	ID        uuid.UUID `json:"id"`
	Username  string    `json:"username"`
	CreatedAt time.Time `json:"created_at"`
}

// AuthResponse represents /v1/auth/register and /v1/auth/login responses.
type AuthResponse struct {
	User        User   `json:"user"`
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
}

// Conversation represents Global Chat or a 1-to-1 DM conversation.
type Conversation struct {
	ID           uuid.UUID `json:"id"`
	Type         string    `json:"type"`
	Name         string    `json:"name"`
	PeerUsername string    `json:"peer_username,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// Message represents a persisted chat message returned by REST history endpoints.
type Message struct {
	ID             int64     `json:"id"`
	ConversationID uuid.UUID `json:"conversation_id"`
	SenderID       uuid.UUID `json:"sender_id"`
	SenderUsername string    `json:"sender_username"`
	ClientMsgID    uuid.UUID `json:"client_msg_id"`
	Content        string    `json:"content"`
	CreatedAt      time.Time `json:"created_at"`
}

// Option customizes a Client.
type Option func(*Client)

// WithHTTPClient overrides the underlying http.Client.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.http = hc
		}
	}
}

// Client communicates with the Termix v1 REST API.
type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient constructs a REST Client targeting baseURL (http:// or https://).
func NewClient(baseURL string, opts ...Option) (*Client, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid server base URL %q", baseURL)
	}

	c := &Client{
		baseURL: trimmed,
		http:    &http.Client{Timeout: defaultHTTPTimeout},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// BaseURL returns the normalized server base URL.
func (c *Client) BaseURL() string {
	return c.baseURL
}

// Health verifies server readiness via GET /healthz.
func (c *Client) Health(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodGet, "/healthz", "", nil, nil)
}

// Register creates a user account and returns a 7-day JWT auth response.
func (c *Client) Register(ctx context.Context, username, password string) (AuthResponse, error) {
	var res AuthResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/auth/register", "", map[string]string{
		"username": username,
		"password": password,
	}, &res)
	return res, err
}

// Login authenticates an existing user and returns a 7-day JWT auth response.
func (c *Client) Login(ctx context.Context, username, password string) (AuthResponse, error) {
	var res AuthResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"username": username,
		"password": password,
	}, &res)
	return res, err
}

// GetGlobalConversation fetches metadata for Global Chat using Bearer auth.
func (c *Client) GetGlobalConversation(ctx context.Context, accessToken string) (Conversation, error) {
	var res struct {
		Conversation Conversation `json:"conversation"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/conversations/global", accessToken, nil, &res); err != nil {
		return Conversation{}, err
	}
	return res.Conversation, nil
}

// ListGlobalMessages fetches up to limit recent messages (ordered ascending by ID) using Bearer auth.
func (c *Client) ListGlobalMessages(ctx context.Context, accessToken string, limit int) ([]Message, error) {
	return c.listMessagesAt(ctx, "/v1/conversations/global/messages", accessToken, limit)
}

// ListConversationMessages fetches up to limit recent messages for conversationID (Global or DM).
func (c *Client) ListConversationMessages(ctx context.Context, accessToken string, conversationID uuid.UUID, limit int) ([]Message, error) {
	return c.listMessagesAt(ctx, "/v1/conversations/"+conversationID.String()+"/messages", accessToken, limit)
}

// OpenDM resolves or creates a 1-to-1 DM conversation with targetUsername.
func (c *Client) OpenDM(ctx context.Context, accessToken, targetUsername string) (Conversation, error) {
	var res struct {
		Conversation Conversation `json:"conversation"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/v1/dms", accessToken, map[string]string{
		"username": targetUsername,
	}, &res); err != nil {
		return Conversation{}, err
	}
	return res.Conversation, nil
}

// ListConversations returns Global Chat and all DM conversations the user belongs to.
func (c *Client) ListConversations(ctx context.Context, accessToken string) ([]Conversation, error) {
	var res struct {
		Conversations []Conversation `json:"conversations"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/conversations", accessToken, nil, &res); err != nil {
		return nil, err
	}
	return res.Conversations, nil
}

func (c *Client) listMessagesAt(ctx context.Context, path, accessToken string, limit int) ([]Message, error) {
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}

	var res struct {
		Messages []Message `json:"messages"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, accessToken, nil, &res); err != nil {
		return nil, err
	}
	return res.Messages, nil
}

func (c *Client) doJSON(ctx context.Context, method, path, accessToken string, reqBody any, dst any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, data)
	}

	if dst != nil && len(data) > 0 {
		if err := json.Unmarshal(data, dst); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

func parseAPIError(status int, body []byte) error {
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && (env.Error.Code != "" || env.Error.Message != "") {
		return &APIError{
			StatusCode: status,
			Code:       env.Error.Code,
			Message:    env.Error.Message,
		}
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(status)
	}
	return &APIError{
		StatusCode: status,
		Message:    msg,
	}
}

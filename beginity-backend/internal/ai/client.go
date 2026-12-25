// Package ai talks to a language model over the chat-completions API that self-hosted
// model servers (Ollama, vLLM, llama.cpp, LocalAI) and most hosted ones share.
package ai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Client calls one model on one server.
type Client struct {
	// BaseURL ends in the API root, for example http://ollama:11434/v1.
	BaseURL string
	Model   string
	// APIKey is optional; self-hosted servers usually need none.
	APIKey  string
	Timeout time.Duration
	// NoThinking tells a reasoning model to answer directly. Servers disagree on how to ask:
	// vLLM reads chat_template_kwargs.enable_thinking=false and Ollama reads
	// reasoning_effort=none (and ignores the other), so both are sent. Without it such a
	// model can spend its whole answer budget on reasoning and return nothing.
	NoThinking bool
	// noEffort is set once a server has refused reasoning_effort, so it is not sent again.
	noEffort atomic.Bool
	// MaxTokens caps the answer. Zero means 300, enough for a short JSON verdict. A model
	// that reasons first needs far more, because its thinking counts against the cap.
	MaxTokens int
	HTTP      *http.Client
}

// Roles a deployment can give its own model (and its own server, since servers such as vLLM
// serve one model each). A role with no model set is off.
const (
	// RoleVision is a model that accepts images: it checks photos and video frames.
	RoleVision = "VISION"
	// RoleReasoning is a slower model that thinks before answering: it takes a second
	// look at text the fast check was unsure about, before a person has to.
	RoleReasoning = "REASONING"
	// RoleAudio is a model that accepts audio and writes down what is said: it turns
	// podcast episodes and video soundtracks into text the text model can judge.
	RoleAudio = "AUDIO"
)

// RoleFromEnv builds the client for a role from AI_<ROLE>_MODEL, AI_<ROLE>_BASE_URL,
// AI_<ROLE>_API_KEY, AI_<ROLE>_TIMEOUT_MS and AI_<ROLE>_THINKING. The URL and key fall
// back to AI_BASE_URL and AI_API_KEY, so one server that hosts every model needs them only
// once. It returns nil, nil when AI_<ROLE>_MODEL is unset: that role is off.
func RoleFromEnv(role string) (*Client, error) {
	get := func(name string) string { return strings.TrimSpace(os.Getenv("AI_" + role + "_" + name)) }
	model := get("MODEL")
	if model == "" {
		return nil, nil
	}
	base := strings.TrimRight(get("BASE_URL"), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(os.Getenv("AI_BASE_URL")), "/")
	}
	u, err := url.Parse(base)
	if base == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("AI_%s_MODEL is set, so AI_%s_BASE_URL (or AI_BASE_URL) must be an http(s) URL such as http://gpu-host:8001/v1", role, role)
	}
	key := get("API_KEY")
	if key == "" {
		key = strings.TrimSpace(os.Getenv("AI_API_KEY"))
	}
	c := &Client{BaseURL: base, Model: model, APIKey: key, Timeout: 30 * time.Second, MaxTokens: 300}
	maxMS := 120000
	if role == RoleReasoning {
		// Thinking takes time and tokens; this model is only ever asked in the background.
		c.Timeout, c.MaxTokens, maxMS = 90*time.Second, 4000, 300000
	}
	if role == RoleAudio {
		// One request carries several minutes of sound, and the model may have to load first.
		c.Timeout, maxMS = 5*time.Minute, 900000
	}
	if raw := get("TIMEOUT_MS"); raw != "" {
		ms, err := strconv.Atoi(raw)
		if err != nil || ms < 1000 || ms > maxMS {
			return nil, fmt.Errorf("AI_%s_TIMEOUT_MS must be between 1000 and %d", role, maxMS)
		}
		c.Timeout = time.Duration(ms) * time.Millisecond
	}
	switch strings.ToLower(get("THINKING")) {
	case "", "on":
	case "off":
		c.NoThinking = true
	default:
		return nil, fmt.Errorf("AI_%s_THINKING must be on, off or empty", role)
	}
	return c, nil
}

// FromEnv builds a client from AI_BASE_URL, AI_MODEL, AI_API_KEY and AI_TIMEOUT_MS.
// It returns nil, nil when AI_BASE_URL is unset: the AI features are then off.
func FromEnv() (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("AI_BASE_URL")), "/")
	if base == "" {
		return nil, nil
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("AI_BASE_URL must be an http(s) URL such as http://ollama:11434/v1")
	}
	model := strings.TrimSpace(os.Getenv("AI_MODEL"))
	if model == "" {
		return nil, errors.New("AI_MODEL must name the model to use when AI_BASE_URL is set")
	}
	timeout := 6 * time.Second
	if raw := strings.TrimSpace(os.Getenv("AI_TIMEOUT_MS")); raw != "" {
		ms, err := strconv.Atoi(raw)
		if err != nil || ms < 500 || ms > 10000 {
			return nil, errors.New("AI_TIMEOUT_MS must be between 500 and 10000")
		}
		timeout = time.Duration(ms) * time.Millisecond
	}
	thinking := strings.ToLower(strings.TrimSpace(os.Getenv("AI_THINKING")))
	if thinking != "" && thinking != "on" && thinking != "off" {
		return nil, errors.New("AI_THINKING must be on, off or empty")
	}
	return &Client{BaseURL: base, Model: model, APIKey: strings.TrimSpace(os.Getenv("AI_API_KEY")), Timeout: timeout, NoThinking: thinking == "off"}, nil
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Chat sends one system instruction and one user message and returns the model's reply.
// Temperature is zero: the same input should get the same answer.
func (c *Client) Chat(ctx context.Context, system, user string) (string, error) {
	return c.send(ctx, system, user)
}

// ChatImages is Chat with pictures attached to the user message, for a model that accepts
// images. Each image is JPEG bytes; they are sent inline, so the model server needs no
// access to storage.
func (c *Client) ChatImages(ctx context.Context, system, user string, jpegs [][]byte) (string, error) {
	parts := []map[string]any{{"type": "text", "text": user}}
	for _, img := range jpegs {
		parts = append(parts, map[string]any{"type": "image_url",
			"image_url": map[string]string{"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(img)}})
	}
	return c.send(ctx, system, parts)
}

// send posts one exchange. userContent is a string, or the list of parts for images.
func (c *Client) send(ctx context.Context, system string, userContent any) (string, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 6 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	maxTokens := c.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 300
	}
	request := map[string]any{
		"model":       c.Model,
		"temperature": 0,
		"max_tokens":  maxTokens,
		"stream":      false,
		"messages": []map[string]any{
			{"role": "system", "content": system},
			{"role": "user", "content": userContent},
		},
	}
	if c.NoThinking {
		request["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
		if !c.noEffort.Load() {
			request["reasoning_effort"] = "none"
		}
	}
	raw, status, err := c.post(ctx, request)
	if err == nil && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) && request["reasoning_effort"] != nil {
		// This server does not know reasoning_effort=none. Ask once more without it, and
		// stop sending it.
		delete(request, "reasoning_effort")
		var again []byte
		if again, status, err = c.post(ctx, request); err == nil && status == http.StatusOK {
			c.noEffort.Store(true)
		}
		raw = again
	}
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ai: model server answered %d", status)
	}
	var out struct {
		Choices []struct {
			Message message `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		return "", errors.New("ai: model server sent no answer")
	}
	if strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", errors.New("ai: the model returned an empty answer (a reasoning model may need AI_THINKING=off)")
	}
	return out.Choices[0].Message.Content, nil
}

// post sends one chat request and returns the raw answer and its status.
func (c *Client) post(ctx context.Context, request map[string]any) ([]byte, int, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.do(req)
}

// do sends a request with the headers every call carries and reads the answer.
func (c *Client) do(req *http.Request) ([]byte, int, error) {
	// Named plainly: some proxies in front of model servers refuse default library agents.
	req.Header.Set("User-Agent", "beginity-backend/1.0")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("ai: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, 0, fmt.Errorf("ai: %w", err)
	}
	return raw, res.StatusCode, nil
}

// Transcribe sends one WAV recording to a model that accepts audio and returns what is
// said in it, in the language it is said in (POST {BaseURL}/audio/transcriptions, the
// endpoint Ollama, vLLM, LocalAI and most hosted servers share). Silence, or sound with no
// speech, comes back as an empty string.
func (c *Client) Transcribe(ctx context.Context, wav []byte) (string, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	_ = form.WriteField("model", c.Model)
	_ = form.WriteField("response_format", "json")
	_ = form.WriteField("temperature", "0")
	part, err := form.CreateFormFile("file", "audio.wav")
	if err != nil {
		return "", err
	}
	if _, err := part.Write(wav); err != nil {
		return "", err
	}
	if err := form.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/audio/transcriptions", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	raw, status, err := c.do(req)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ai: model server answered %d to a transcription request", status)
	}
	var out struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Text == nil {
		return "", errors.New("ai: model server sent no transcript")
	}
	return strings.TrimSpace(*out.Text), nil
}

// ParseVerdict reads a model's JSON verdict: {"decision":"allow|hold|block","category":"...",
// "reason":"..."}. Models wrap JSON in prose or code fences, so the first "{" to the last "}"
// is what gets read. ok is false when there is no usable decision.
func ParseVerdict(reply string) (decision, category, reason string, ok bool) {
	start, end := strings.Index(reply, "{"), strings.LastIndex(reply, "}")
	if start < 0 || end <= start {
		return "", "", "", false
	}
	var raw struct{ Decision, Category, Reason string }
	if err := json.Unmarshal([]byte(reply[start:end+1]), &raw); err != nil {
		return "", "", "", false
	}
	decision = strings.ToLower(strings.TrimSpace(raw.Decision))
	if decision != "allow" && decision != "hold" && decision != "block" {
		return "", "", "", false
	}
	category = strings.TrimSpace(raw.Category)
	if category == "" {
		category = "other"
	}
	return decision, category, strings.TrimSpace(raw.Reason), true
}

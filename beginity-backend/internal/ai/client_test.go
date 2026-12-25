package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestChatSendsTheModelAndReturnsTheReply(t *testing.T) {
	var got map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path %s", r.URL.Path)
		}
		auth = r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hello"}}]}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1", Model: "local-model", APIKey: "k"}
	reply, err := c.Chat(context.Background(), "sys", "usr")
	if err != nil || reply != "hello" {
		t.Fatalf("reply %q err %v", reply, err)
	}
	if got["model"] != "local-model" || got["temperature"].(float64) != 0 || auth != "Bearer k" {
		t.Fatalf("request %v auth %q", got, auth)
	}
	if _, sent := got["chat_template_kwargs"]; sent {
		t.Fatal("the thinking switch was sent without being asked for")
	}
	c.NoThinking = true
	if _, err := c.Chat(context.Background(), "sys", "usr"); err != nil {
		t.Fatal(err)
	}
	if kw, _ := got["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != false {
		t.Fatalf("thinking was not switched off: %v", got["chat_template_kwargs"])
	}
	// Ollama ignores chat_template_kwargs and reads this instead; both are sent.
	if got["reasoning_effort"] != "none" {
		t.Fatalf("thinking was not switched off the way Ollama reads it: %v", got["reasoning_effort"])
	}
}

// A server that does not know reasoning_effort=none refuses the request. The answer must
// still arrive, and the server must not be asked that way again.
func TestThinkingOffSurvivesAServerThatRefusesReasoningEffort(t *testing.T) {
	var withEffort, without int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got map[string]any
		json.NewDecoder(r.Body).Decode(&got)
		if _, sent := got["reasoning_effort"]; sent {
			withEffort++
			http.Error(w, `{"error":"unknown value for reasoning_effort"}`, http.StatusBadRequest)
			return
		}
		without++
		if kw, _ := got["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != false {
			t.Errorf("the retry dropped the other switch too: %v", got)
		}
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hello"}}]}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1", Model: "m", NoThinking: true}
	for i := 0; i < 3; i++ {
		if reply, err := c.Chat(context.Background(), "sys", "usr"); err != nil || reply != "hello" {
			t.Fatalf("call %d: %q %v", i, reply, err)
		}
	}
	if withEffort != 1 || without != 3 {
		t.Fatalf("reasoning_effort was sent %d times and left out %d times; want 1 and 3", withEffort, without)
	}
}

func TestTranscribeSendsTheRecordingAndReturnsTheText(t *testing.T) {
	var model, format, auth string
	var file []byte
	reply := `{"text":"  We raised our seed round.  "}`
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("path %s", r.URL.Path)
		}
		auth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("not a multipart form: %v", err)
		}
		model, format = r.FormValue("model"), r.FormValue("response_format")
		if f, _, err := r.FormFile("file"); err == nil {
			file, _ = io.ReadAll(f)
		}
		w.WriteHeader(status)
		w.Write([]byte(reply))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1", Model: "ears", APIKey: "k"}
	text, err := c.Transcribe(context.Background(), []byte("RIFF-not-really"))
	if err != nil || text != "We raised our seed round." {
		t.Fatalf("text %q err %v", text, err)
	}
	if model != "ears" || format != "json" || auth != "Bearer k" || string(file) != "RIFF-not-really" {
		t.Fatalf("request: model %q format %q auth %q file %q", model, format, auth, file)
	}
	// Nobody speaking is an answer, not a failure.
	reply = `{"text":""}`
	if text, err := c.Transcribe(context.Background(), []byte("x")); err != nil || text != "" {
		t.Fatalf("silence: %q %v", text, err)
	}
	// A server that answers with something else, or refuses, is a failure.
	reply = `{"error":{"message":"model does not support audio"}}`
	if _, err := c.Transcribe(context.Background(), []byte("x")); err == nil {
		t.Fatal("an answer with no transcript was accepted")
	}
	reply, status = `{"text":"ignored"}`, http.StatusNotFound
	if _, err := c.Transcribe(context.Background(), []byte("x")); err == nil {
		t.Fatal("a 404 was accepted")
	}
}

func TestChatRejectsAnEmptyAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","reasoning_content":"thinking..."}}]}`))
	}))
	defer srv.Close()
	if _, err := (&Client{BaseURL: srv.URL, Model: "m"}).Chat(context.Background(), "s", "u"); err == nil || !strings.Contains(err.Error(), "AI_THINKING") {
		t.Fatalf("an empty answer was accepted: %v", err)
	}
}

func TestChatFailsOnServerErrorsAndTimeouts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "slow") {
			time.Sleep(300 * time.Millisecond)
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	if _, err := (&Client{BaseURL: srv.URL, Model: "m"}).Chat(context.Background(), "s", "u"); err == nil {
		t.Fatal("a 502 was accepted")
	}
	if _, err := (&Client{BaseURL: srv.URL + "/slow", Model: "m", Timeout: 50 * time.Millisecond}).Chat(context.Background(), "s", "u"); err == nil {
		t.Fatal("a slow server did not time out")
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("AI_BASE_URL", "")
	if c, err := FromEnv(); c != nil || err != nil {
		t.Fatalf("unset must mean off: %v %v", c, err)
	}
	t.Setenv("AI_BASE_URL", "http://ollama:11434/v1/")
	t.Setenv("AI_MODEL", "")
	if _, err := FromEnv(); err == nil {
		t.Fatal("a missing model name was accepted")
	}
	t.Setenv("AI_MODEL", "llama")
	c, err := FromEnv()
	if err != nil || c.BaseURL != "http://ollama:11434/v1" || c.Model != "llama" || c.Timeout != 6*time.Second {
		t.Fatalf("%+v %v", c, err)
	}
	t.Setenv("AI_BASE_URL", "ftp://x")
	if _, err := FromEnv(); err == nil {
		t.Fatal("a non-http URL was accepted")
	}
}

func TestChatImagesSendsEachPictureInline(t *testing.T) {
	var got struct {
		Model     string `json:"model"`
		MaxTokens int    `json:"max_tokens"`
		Messages  []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"decision\":\"allow\"}"}}]}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1", Model: "vision-model"}
	if _, err := c.ChatImages(context.Background(), "policy", "Kind of upload: picture.", [][]byte{{0xFF, 0xD8, 0xFF}}); err != nil {
		t.Fatal(err)
	}
	if got.Model != "vision-model" || got.MaxTokens != 300 || len(got.Messages) != 2 || got.Messages[0].Role != "system" {
		t.Fatalf("request %+v", got)
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(got.Messages[1].Content, &parts); err != nil {
		t.Fatalf("the user message must be a list of parts: %s", got.Messages[1].Content)
	}
	if len(parts) != 2 || parts[0].Type != "text" || parts[0].Text != "Kind of upload: picture." ||
		parts[1].Type != "image_url" || parts[1].ImageURL.URL != "data:image/jpeg;base64,/9j/" {
		t.Fatalf("parts %+v", parts)
	}
}

func TestRoleFromEnv(t *testing.T) {
	for _, k := range []string{"AI_BASE_URL", "AI_API_KEY", "AI_VISION_MODEL", "AI_VISION_BASE_URL", "AI_VISION_API_KEY", "AI_VISION_TIMEOUT_MS",
		"AI_VISION_THINKING", "AI_REASONING_MODEL", "AI_REASONING_BASE_URL", "AI_REASONING_TIMEOUT_MS", "AI_REASONING_THINKING"} {
		t.Setenv(k, "")
	}
	// No model named: the role is off, and that is not an error.
	if c, err := RoleFromEnv(RoleVision); c != nil || err != nil {
		t.Fatalf("unset role: %v %v", c, err)
	}
	// A model with nowhere to send it is a configuration mistake.
	t.Setenv("AI_VISION_MODEL", "qwen-vl")
	if _, err := RoleFromEnv(RoleVision); err == nil {
		t.Fatal("a vision model without a server was accepted")
	}
	// One server hosting everything: the shared address and key are used.
	t.Setenv("AI_BASE_URL", "http://gpu:8000/v1/")
	t.Setenv("AI_API_KEY", "shared")
	c, err := RoleFromEnv(RoleVision)
	if err != nil || c.BaseURL != "http://gpu:8000/v1" || c.Model != "qwen-vl" || c.APIKey != "shared" || c.Timeout != 30*time.Second {
		t.Fatalf("vision on the shared server: %+v %v", c, err)
	}
	// A server of its own (one model per server, as vLLM does it) wins over the shared one.
	t.Setenv("AI_VISION_BASE_URL", "http://gpu:8002/v1")
	t.Setenv("AI_VISION_API_KEY", "own")
	t.Setenv("AI_VISION_TIMEOUT_MS", "45000")
	if c, _ = RoleFromEnv(RoleVision); c.BaseURL != "http://gpu:8002/v1" || c.APIKey != "own" || c.Timeout != 45*time.Second {
		t.Fatalf("vision on its own server: %+v", c)
	}
	// The reasoning model thinks, so it gets time and room to answer.
	t.Setenv("AI_REASONING_MODEL", "deepseek-r1")
	r, err := RoleFromEnv(RoleReasoning)
	if err != nil || r.Timeout < time.Minute || r.MaxTokens < 2000 || r.NoThinking {
		t.Fatalf("reasoning defaults: %+v %v", r, err)
	}
	t.Setenv("AI_REASONING_THINKING", "sometimes")
	if _, err := RoleFromEnv(RoleReasoning); err == nil {
		t.Fatal("a nonsense thinking setting was accepted")
	}
	// The audio model is sent minutes of sound at a time, so it gets minutes to answer.
	t.Setenv("AI_AUDIO_MODEL", "")
	if c, err := RoleFromEnv(RoleAudio); c != nil || err != nil {
		t.Fatalf("unset audio role: %v %v", c, err)
	}
	t.Setenv("AI_AUDIO_MODEL", "gemma4:e4b")
	au, err := RoleFromEnv(RoleAudio)
	if err != nil || au.Model != "gemma4:e4b" || au.BaseURL != "http://gpu:8000/v1" || au.Timeout != 5*time.Minute {
		t.Fatalf("audio defaults: %+v %v", au, err)
	}
}

func TestParseVerdict(t *testing.T) {
	d, c, r, ok := ParseVerdict("Sure, here it is:\n```json\n{\"decision\":\"Hold\",\"category\":\"swimwear\",\"reason\":\"Unclear.\"}\n```")
	if !ok || d != "hold" || c != "swimwear" || r != "Unclear." {
		t.Fatalf("%q %q %q %v", d, c, r, ok)
	}
	for _, bad := range []string{"", "allow", `{"decision":"maybe"}`, `{"decision":`} {
		if _, _, _, ok := ParseVerdict(bad); ok {
			t.Errorf("%q was read as a verdict", bad)
		}
	}
}

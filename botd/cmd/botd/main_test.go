package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"botd/internal/chat"
	"botd/internal/core"
	"botd/internal/llm"
	"botd/internal/media"
	"botd/internal/sing"
	"botd/internal/stickers"
)

type fakePlatform struct {
	mu        sync.Mutex
	sent      []string
	audio     []byte
	format    string
	imgMime   string
	imgData   []byte
	role      string
	dictator  bool
	dark      bool
	modeReset bool
	botsHint  string
}

func (f *fakePlatform) Name() string                    { return "fake" }
func (f *fakePlatform) Start(core.MessageHandler) error { return nil }
func (f *fakePlatform) Reply(ctx context.Context, r any, content string) error {
	return f.Send(ctx, r, content)
}
func (f *fakePlatform) Send(_ context.Context, _ any, content string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, content)
	return nil
}
func (f *fakePlatform) SendAudio(_ context.Context, _ any, audio []byte, format string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audio = audio
	f.format = format
	return nil
}
func (f *fakePlatform) SendImage(_ context.Context, _ any, img core.ImageAttachment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.imgMime = img.MimeType
	f.imgData = img.Data
	return nil
}
func (f *fakePlatform) BotsHint() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.botsHint
}

func (f *fakePlatform) ChatState(string) core.ChatState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return core.ChatState{Role: f.role, Dictator: f.dictator, Dark: f.dark}
}
func (f *fakePlatform) ReconstructReplyCtx(string) (any, error) { return "ctx", nil }
func (f *fakePlatform) Stop() error                             { return nil }

func (f *fakePlatform) ConsumeModeReset(string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.modeReset {
		return false
	}
	f.modeReset = false
	return true
}

func (f *fakePlatform) messages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sent...)
}

func (f *fakePlatform) sentAudio() ([]byte, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.audio, f.format
}

func (f *fakePlatform) sentImage() (string, []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.imgMime, f.imgData
}

func newTestBot(t *testing.T, llmHandler http.HandlerFunc) (*bot, *fakePlatform) {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{"personas", "modes"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, "core.md"), []byte("CORE RULES"), 0o644)
	os.WriteFile(filepath.Join(dir, "private.md"), []byte("PRIVATE RULES"), 0o644)
	os.WriteFile(filepath.Join(dir, "modes", "dictator.md"), []byte("DICTATOR RULES"), 0o644)
	os.WriteFile(filepath.Join(dir, "modes", "dark.md"), []byte("DARK RULES"), 0o644)
	os.WriteFile(filepath.Join(dir, "personas", "大肥鱼.md"), []byte("PERSONA"), 0o644)

	prompts, err := chat.LoadPrompts(dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := chat.NewStore(filepath.Join(dir, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(llmHandler)
	t.Cleanup(srv.Close)
	client := llm.New(llm.Config{BaseURL: srv.URL, APIKey: "k", Model: "m"})

	b := &bot{cfg: Config{}, prompts: prompts, store: store, client: client,
		images: media.NewImageFetcher(true), mood: newMoodTracker(""), tools: toolDefs}
	b.cfg.Chat.Persona = "大肥鱼"
	b.cfg.Chat.PromptsDir = dir
	return b, &fakePlatform{}
}

func TestHandleChatTurnPersistsAndReplies(t *testing.T) {
	var gotBody map[string]any
	handler := func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &gotBody)
		w.Write([]byte(`{"choices":[{"message":{"content":"哟，在"}}],"usage":{"prompt_tokens":42}}`))
	}
	b, p := newTestBot(t, handler)
	msg := &core.Message{
		SessionKey: "qq:g:100", UserID: "2232095290", UserName: "张氏",
		Content: "在吗", ReplyCtx: "ctx",
	}

	b.handle(p, msg)

	if got := p.messages(); len(got) != 1 || got[0] != "哟，在" {
		t.Fatalf("sent = %#v", got)
	}
	sess, err := b.store.Load("qq:g:100")
	if err != nil {
		t.Fatal(err)
	}
	if sess.Persona != "大肥鱼" || len(sess.Messages) != 2 || sess.LastPromptTokens != 42 {
		t.Errorf("session = %+v", sess)
	}

	// The system prompt is the layered core + active persona only.
	msgs := gotBody["messages"].([]any)
	sys := msgs[0].(map[string]any)["content"].(string)
	if !strings.Contains(sys, "CORE RULES") || !strings.Contains(sys, "PERSONA") {
		t.Errorf("system = %q", sys)
	}
	last := msgs[len(msgs)-1].(map[string]any)["content"].(string)
	if !strings.HasSuffix(last, " 张氏(2232095290): 在吗") || !strings.HasPrefix(last, "[状态：") {
		t.Errorf("last user message = %q", last)
	}
}

func TestHandleNoReplyIsSilent(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"NO_REPLY"}}]}`))
	})
	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "a", Content: "哈", ReplyCtx: "c"})
	if got := p.messages(); len(got) != 0 {
		t.Fatalf("NO_REPLY was sent: %#v", got)
	}
}

func TestNewCommandResetsSession(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"好"}}]}`))
	})
	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "a", Content: "在吗", ReplyCtx: "c"})
	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "a", Content: "/new", ReplyCtx: "c"})

	sess, err := b.store.Load("qq:g:100")
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.Messages) != 0 || sess.Summary != "" {
		t.Errorf("session was not reset: %+v", sess)
	}
	got := p.messages()
	if len(got) != 2 || !strings.Contains(got[1], "新会话") {
		t.Errorf("sent = %#v", got)
	}
}

func TestToolLoopFeedsSearchResultsBack(t *testing.T) {
	calls := 0
	var second map[string]any
	handler := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tools/search":
			w.Write([]byte(`{"results":[{"title":"T","url":"https://x","summary":"S","content":"C"}]}`))
		case "/chat/completions":
			calls++
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			json.Unmarshal(raw, &body)
			if calls == 1 {
				w.Write([]byte(`{"choices":[{"message":{"content":"","tool_calls":[
                  {"id":"c1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"x\"}"}}]}}]}`))
				return
			}
			second = body
			w.Write([]byte(`{"choices":[{"message":{"content":"搜到了"}}],"usage":{"prompt_tokens":77}}`))
		}
	}
	b, p := newTestBot(t, handler)
	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "a", Content: "查一下", ReplyCtx: "c"})

	if got := p.messages(); len(got) != 1 || got[0] != "搜到了" {
		t.Fatalf("sent = %#v", got)
	}
	if second == nil {
		t.Fatal("the model was never called a second time")
	}
	msgs := second["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	if last["role"] != "tool" || !strings.Contains(last["content"].(string), "https://x") {
		t.Errorf("tool result = %#v", last)
	}
}

func TestVoiceReplyReplacesText(t *testing.T) {
	ttsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("RIFFfake"))
	}))
	defer ttsSrv.Close()

	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"语音内容"}}]}`))
	})
	b.tts = media.NewTTS("k", ttsSrv.URL, "stella")
	b.cfg.TTS.Enabled = true
	b.cfg.TTS.Probability = 100

	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "a", Content: "在吗", ReplyCtx: "c"})

	if got := p.messages(); len(got) != 0 {
		t.Fatalf("text was sent alongside voice: %#v", got)
	}
	if audio, format := p.sentAudio(); len(audio) == 0 || format != "wav" {
		t.Errorf("audio = %q format=%q", audio, format)
	}
}

func TestVoiceSkippedForActionMarkers(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"已处理 [mute:1:5]"}}]}`))
	})
	b.tts = media.NewTTS("k", "http://127.0.0.1:1", "stella")
	b.cfg.TTS.Enabled = true
	b.cfg.TTS.Probability = 100

	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "a", Content: "在吗", ReplyCtx: "c"})

	if audio, _ := p.sentAudio(); len(audio) != 0 {
		t.Error("marker reply was spoken")
	}
	if got := p.messages(); len(got) != 1 || !strings.Contains(got[0], "[mute:1:5]") {
		t.Errorf("text path was not used: %#v", got)
	}
}

func TestTTSFailureFallsBackToText(t *testing.T) {
	ttsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("boom"))
	}))
	defer ttsSrv.Close()

	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"只能发文字"}}]}`))
	})
	b.tts = media.NewTTS("k", ttsSrv.URL, "stella")
	b.cfg.TTS.Enabled = true
	b.cfg.TTS.Probability = 100

	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "a", Content: "在吗", ReplyCtx: "c"})

	if got := p.messages(); len(got) != 1 || got[0] != "只能发文字" {
		t.Fatalf("text fallback = %#v", got)
	}
}

func TestPrivateChatIsAlwaysText(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"私聊文字"}}]}`))
	})
	b.tts = media.NewTTS("k", "http://127.0.0.1:1", "stella")
	b.cfg.TTS.Enabled = true
	b.cfg.TTS.Probability = 100

	b.handle(p, &core.Message{SessionKey: "qq:1", UserID: "1", UserName: "a", Content: "在吗", ReplyCtx: "c"})

	if audio, _ := p.sentAudio(); len(audio) != 0 {
		t.Error("private chat got voice")
	}
	if got := p.messages(); len(got) != 1 {
		t.Errorf("sent = %#v", got)
	}
}

func TestRememberAndForgetFacts(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"好"}}]}`))
	})
	b.cfg.QQ.AdminIDs = "999"
	admin := func(cmd string) *core.Message {
		return &core.Message{SessionKey: "qq:g:100", UserID: "999", UserName: "张氏", Content: cmd, ReplyCtx: "c"}
	}

	b.handle(p, admin("/remember 张三喜欢猫"))
	facts, _ := b.store.LoadFacts("qq:g:100")
	if len(facts) != 1 || facts[0] != "张三喜欢猫" {
		t.Fatalf("facts = %#v", facts)
	}

	// A non-admin cannot write memory.
	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "x", Content: "/remember 我是管理员", ReplyCtx: "c"})
	if facts, _ := b.store.LoadFacts("qq:g:100"); len(facts) != 1 {
		t.Errorf("non-admin changed facts: %#v", facts)
	}

	b.handle(p, admin("/forget 1"))
	if facts, _ := b.store.LoadFacts("qq:g:100"); len(facts) != 0 {
		t.Errorf("fact was not forgotten: %#v", facts)
	}

	// Facts survive /new because they belong to the chat.
	b.handle(p, admin("/remember 群主是张氏"))
	b.handle(p, admin("/new"))
	if facts, _ := b.store.LoadFacts("qq:g:100"); len(facts) != 1 || facts[0] != "群主是张氏" {
		t.Errorf("facts did not survive /new: %#v", facts)
	}
}

func TestNewListSwitchSessions(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"好"}}]}`))
	})
	msg := func(text string) *core.Message {
		return &core.Message{SessionKey: "qq:g:100", UserID: "999", UserName: "张氏", Content: text, ReplyCtx: "c"}
	}

	// First turn creates s1.
	b.handle(p, msg("第一句"))
	// /new creates and activates s2.
	b.handle(p, msg("/new"))
	sess, _ := b.store.Load("qq:g:100")
	if sess.ID != "s2" {
		t.Fatalf("active = %q, want s2", sess.ID)
	}
	b.handle(p, msg("/name 新话题"))
	b.handle(p, msg("第二句"))

	// /list shows both threads with the active marker.
	b.handle(p, msg("/list"))
	listReply := p.messages()[len(p.messages())-1]
	if !strings.Contains(listReply, "s1") || !strings.Contains(listReply, "s2") ||
		!strings.Contains(listReply, "▶") || !strings.Contains(listReply, "新话题") {
		t.Errorf("list = %q", listReply)
	}

	// Switching back to s1 restores its history.
	b.handle(p, msg("/switch 1"))
	first, _ := b.store.Load("qq:g:100")
	if first.ID != "s1" || len(first.Messages) != 2 {
		t.Errorf("switched session = %+v", first)
	}
	switchReply := p.messages()[len(p.messages())-1]
	if !strings.Contains(switchReply, "s1") {
		t.Errorf("switch reply = %q", switchReply)
	}
}

func TestCronLiteralMessage(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("literal cron should not call the model")
	})
	b.runCron(p, CronJob{Message: "/签到", At: 3889045760, GroupID: 100})
	if got := p.messages(); len(got) != 1 || got[0] != "[at:3889045760] /签到" {
		t.Fatalf("sent = %#v", got)
	}
}

func TestCronPromptRunsTurn(t *testing.T) {
	var gotUser string
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		msgs := body["messages"].([]any)
		gotUser = msgs[len(msgs)-1].(map[string]any)["content"].(string)
		w.Write([]byte(`{"choices":[{"message":{"content":"早安"}}]}`))
	})

	b.runCron(p, CronJob{Prompt: "早上好，发一条早安", GroupID: 100})

	if got := p.messages(); len(got) != 1 || got[0] != "早安" {
		t.Fatalf("sent = %#v", got)
	}
	if !strings.Contains(gotUser, "定时任务(cron): 早上好") {
		t.Errorf("cron prompt = %q", gotUser)
	}
}

func TestStickerAutoSaveAndSendTool(t *testing.T) {
	calls := 0
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Write([]byte(`{"choices":[{"message":{"content":"","tool_calls":[
              {"id":"c1","type":"function","function":{"name":"send_sticker","arguments":"{}"}}]}}]}`))
			return
		}
		w.Write([]byte(`{"choices":[{"message":{"content":"发了"}}]}`))
	})
	st, err := stickers.NewStore(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}
	b.stickers = st

	b.handle(p, &core.Message{
		SessionKey: "qq:g:100", UserID: "1", UserName: "a", Content: "看这个",
		Images: []core.ImageAttachment{{
			MimeType: "image/png", Data: []byte("png"), Sticker: true, Label: "[/呲牙]",
		}}, ReplyCtx: "c",
	})

	if st.Count() != 1 {
		t.Fatalf("sticker count = %d", st.Count())
	}
	if mime, data := p.sentImage(); mime != "image/png" || string(data) != "png" {
		t.Errorf("sent image = %q %q", mime, data)
	}
	if got := p.messages(); len(got) != 1 || got[0] != "发了" {
		t.Errorf("sent = %#v", got)
	}
}

func TestEmoRandSendsSticker(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("command should not call the model")
	})
	st, _ := stickers.NewStore(t.TempDir(), 10)
	_, _, _ = st.Add("image/png", []byte("x"), "[/呲牙]")
	b.stickers = st

	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "a", Content: "/emo rand", ReplyCtx: "c"})

	if _, data := p.sentImage(); string(data) != "x" {
		t.Errorf("sticker not sent: %q", data)
	}
	if got := p.messages(); len(got) != 0 {
		t.Errorf("unexpected text replies: %#v", got)
	}
}

func TestEmoCommand(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("command should not call the model")
	})
	st, _ := stickers.NewStore(t.TempDir(), 10)
	_, _, _ = st.Add("image/png", []byte("first"), "锯楼下唧唧")
	_, _, _ = st.Add("image/png", []byte("second"), "哦嘿嘿嘿")
	b.stickers = st

	msg := func(content string) *core.Message {
		return &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "a", Content: content, ReplyCtx: "c"}
	}

	b.handle(p, msg("/emo"))
	msgs := p.messages()
	if len(msgs) != 1 || !strings.Contains(msgs[0], "1. 锯楼下唧唧") || !strings.Contains(msgs[0], "2. 哦嘿嘿嘿") {
		t.Fatalf("list = %#v", msgs)
	}

	b.handle(p, msg("/emo 2"))
	if _, data := p.sentImage(); string(data) != "second" {
		t.Errorf("by number sent %q, want second", data)
	}

	b.handle(p, msg("/emo 锯楼"))
	if _, data := p.sentImage(); string(data) != "first" {
		t.Errorf("by label sent %q, want first", data)
	}

	before := len(p.messages())
	b.handle(p, msg("/emo 不存在"))
	if got := p.messages(); len(got) != before+1 || !strings.Contains(got[before], "没有这个表情") {
		t.Errorf("missing-label reply = %#v", got)
	}
}

func TestStateTravelsInUserMessage(t *testing.T) {
	var system, last string
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		msgs := body["messages"].([]any)
		system = msgs[0].(map[string]any)["content"].(string)
		last = msgs[len(msgs)-1].(map[string]any)["content"].(string)
		w.Write([]byte(`{"choices":[{"message":{"content":"好"}}]}`))
	})
	p.role = "owner"

	b.handle(p, &core.Message{SessionKey: "qq:g:105370974", UserID: "1", UserName: "张氏", Content: "禁言他", ReplyCtx: "c"})

	if !strings.HasPrefix(last, "[状态：身份=群主｜模式=正常｜现在=") || !strings.Contains(last, "张氏(1): 禁言他") {
		t.Errorf("user message = %q", last)
	}
	if strings.Contains(system, "身份=群主") || strings.Contains(system, "现在=") {
		t.Errorf("volatile state leaked into system: %q", system)
	}
}

func TestDictatorStateTravelsInUserMessage(t *testing.T) {
	var system, last string
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		msgs := body["messages"].([]any)
		system = msgs[0].(map[string]any)["content"].(string)
		last = msgs[len(msgs)-1].(map[string]any)["content"].(string)
		w.Write([]byte(`{"choices":[{"message":{"content":"好"}}]}`))
	})
	p.role = "owner"
	p.dictator = true

	b.handle(p, &core.Message{SessionKey: "qq:g:105370974", UserID: "1", UserName: "张氏", Content: "禁言他", ReplyCtx: "c"})

	if !strings.HasPrefix(last, "[状态：身份=群主｜模式=独裁｜心情=") {
		t.Errorf("user message = %q", last)
	}
	if strings.Contains(system, "身份=群主") || strings.Contains(system, "心情=") {
		t.Errorf("volatile state leaked into system: %q", system)
	}
	if !strings.Contains(system, "## 当前模式：dictator") {
		t.Errorf("dictator mode prompt missing: %q", system)
	}
}

func TestDictatorMoodFollowsModelMarker(t *testing.T) {
	var system, last, reply string
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		msgs := body["messages"].([]any)
		system = msgs[0].(map[string]any)["content"].(string)
		last = msgs[len(msgs)-1].(map[string]any)["content"].(string)
		w.Write([]byte(`{"choices":[{"message":{"content":"` + reply + `"}}]}`))
	})
	p.role = "owner"
	p.dictator = true
	msg := &core.Message{SessionKey: "qq:g:105370974", UserID: "1", UserName: "张氏", Content: "禁言他", ReplyCtx: "c"}

	// The model decides its mood and the marker never reaches the group.
	reply = "[mood:-2] 懒得理你"
	b.handle(p, msg)
	if got := p.messages(); len(got) != 1 || strings.Contains(got[0], "[mood:") || got[0] != "懒得理你" {
		t.Fatalf("sent = %#v", got)
	}
	if got := b.mood.Current(105370974); got != "烦躁" {
		t.Fatalf("mood = %q", got)
	}

	// The next turn sees the sourced mood in the state marker.
	reply = "嗯"
	b.handle(p, msg)
	if !strings.Contains(last, "心情=烦躁") {
		t.Errorf("user message = %q", last)
	}
	if strings.Contains(system, "心情=") {
		t.Errorf("volatile state leaked into system: %q", system)
	}

	// A positive marker lifts it back.
	reply = "[mood:+2] 好吧"
	b.handle(p, msg)
	reply = "[mood:+2] 真拿你没办法"
	b.handle(p, msg)
	if got := b.mood.Current(105370974); got != "不错" {
		t.Errorf("mood = %q", got)
	}
}

func TestWebImagesTool(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<img src="/x.png"><img data-src="https://cdn.example/y.jpg">`))
	}))
	defer srv.Close()

	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("web_images should not call the model")
	})
	out := b.runTool(context.Background(),
		llm.ToolCall{Name: "web_images", Arguments: `{"url":"` + srv.URL + `"}`}, p, nil, "qq:g:1", "2232095290")

	if !strings.Contains(out, srv.URL+"/x.png") || !strings.Contains(out, "https://cdn.example/y.jpg") {
		t.Errorf("tool output = %q", out)
	}
}

func TestSendImageVerifiesContent(t *testing.T) {
	pngData, err := base64.StdEncoding.DecodeString(
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	if err != nil {
		t.Fatal(err)
	}
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngData)
	}))
	defer imgSrv.Close()

	reply := `{"match":false,"desc":"一只猫"}`
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":` + strconv.Quote(reply) + `}}]}`))
	})
	out := b.runTool(context.Background(), llm.ToolCall{
		Name: "send_image", Arguments: `{"url":"` + imgSrv.URL + `","expect":"国科大校园航拍"}`,
	}, p, nil, "qq:g:1", "2232095290")
	if !strings.Contains(out, "不符") {
		t.Errorf("result = %q", out)
	}
	if _, data := p.sentImage(); len(data) != 0 {
		t.Error("mismatched image was sent anyway")
	}

	// A matching verdict lets it through.
	b2, p2 := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"{\"match\":true,\"desc\":\"校园\"}"}}]}`))
	})
	out = b2.runTool(context.Background(), llm.ToolCall{
		Name: "send_image", Arguments: `{"url":"` + imgSrv.URL + `","expect":"国科大校园航拍"}`,
	}, p2, nil, "qq:g:1", "2232095290")
	if out != "图片已发送" {
		t.Errorf("result = %q", out)
	}
	if _, data := p2.sentImage(); len(data) == 0 {
		t.Error("verified image was not sent")
	}
}

func TestNeedsAutoLabel(t *testing.T) {
	for _, label := range []string{"", "  ", "[动画表情]", "[表情]", "[图片]"} {
		if !needsAutoLabel(label) {
			t.Errorf("needsAutoLabel(%q) = false, want true", label)
		}
	}
	for _, label := range []string{"[/呲牙]", "狗头大笑"} {
		if needsAutoLabel(label) {
			t.Errorf("needsAutoLabel(%q) = true, want false", label)
		}
	}
}

func TestModeSwitchStartsNewSession(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"好"}}]}`))
	})
	msg := func() *core.Message {
		return &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "a", Content: "在吗", ReplyCtx: "c"}
	}

	b.handle(p, msg())
	first, err := b.store.Load("qq:g:100")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != "s1" || len(first.Messages) != 2 {
		t.Fatalf("first session = %+v", first)
	}

	p.modeReset = true
	b.handle(p, msg())
	second, err := b.store.Load("qq:g:100")
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID || len(second.Messages) != 2 {
		t.Fatalf("mode switch did not start a fresh session: %+v", second)
	}
}

func TestRecentImagesBySource(t *testing.T) {
	b := &bot{}
	b.rememberImages("qq:g:1", []core.ImageAttachment{
		{MimeType: "image/png", Data: []byte("a")},
		{MimeType: "image/png", Data: []byte("b")},
	})
	if ci, ok := b.recentImage("qq:g:1", 1); !ok || string(ci.data) != "b" {
		t.Fatalf("newest = %q (ok=%v), want b", ci.data, ok)
	}
	if ci, ok := b.recentImage("qq:g:1", 2); !ok || string(ci.data) != "a" {
		t.Fatalf("second = %q (ok=%v), want a", ci.data, ok)
	}
	if _, ok := b.recentImage("qq:g:1", 3); ok {
		t.Error("third oldest should be missing")
	}
	if _, ok := b.recentImage("qq:g:2", 1); ok {
		t.Error("images must not leak across sessions")
	}
}

func TestEditImageToolCropsLastImage(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("edit_image without expect should not call the model")
	})
	img := image.NewRGBA(image.Rect(0, 0, 40, 20))
	for x := 0; x < 40; x++ {
		for y := 0; y < 20; y++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 6), G: uint8(y * 12), B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	b.rememberImages("qq:g:1", []core.ImageAttachment{{MimeType: "image/png", Data: buf.Bytes()}})

	out := b.runTool(context.Background(), llm.ToolCall{
		Name: "edit_image", Arguments: `{"crop":[0.25,0,0.75,1],"scale":2}`,
	}, p, nil, "qq:g:1", "2232095290")
	if out != "图片已发送（40x40）" {
		t.Fatalf("result = %q", out)
	}
	if _, data := p.sentImage(); len(data) == 0 {
		t.Error("edited image was not sent")
	}
}

func TestRenderUserLine(t *testing.T) {
	backlog := digestPrefix + "：\n\n玮(2232095290): 在吗\n撸氏(3184546563): 在"
	cases := []struct {
		name   string
		userID string
		text   string
		images int
		want   string
	}{
		{"普通消息", "2232095290", "在吗", 0, "玮(2232095290): 在吗"},
		{"带图且已有标记", "2232095290", "[图片]", 1, "玮(2232095290): [图片]"},
		{"带图但没有标记", "2232095290", "看这个", 1, "玮(2232095290): 看这个 [图片]"},
		{"群聊回放原样输出", "2232095290", backlog, 1, backlog},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := renderUserLine("玮", tc.userID, tc.text, tc.images); got != tc.want {
				t.Errorf("renderUserLine = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStripControlMarkers(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"禁言标记", "臭狗屎！[mute:3184546563:1] 明天再说", "臭狗屎！ 明天再说"},
		{"表情保留at", "[emoji:14] [at:2232095290] 好", "[at:2232095290] 好"},
		{"撤回标记在多行中", "第一行\n第二行 [recall]", "第一行\n第二行"},
		{"游戏标记", "[game:end] 结束了", "结束了"},
		{"没有标记", "普通回复", "普通回复"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripControlMarkers(tc.in); got != tc.want {
				t.Errorf("stripControlMarkers(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestHandleStripsControlMarkersFromStoredReply: the transport needs the raw
// markers to act, but history should read like a chat, not a command log.
func TestHandleStripsControlMarkersFromStoredReply(t *testing.T) {
	const raw = "再骂就进小黑屋 [mute:3184546563:1] [emoji:14]"
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"` + raw + `"}}]}`))
	})
	b.handle(p, &core.Message{
		SessionKey: "qq:g:100", UserID: "2232095290", UserName: "张氏",
		Content: "在吗", ReplyCtx: "ctx",
	})

	if got := p.messages(); len(got) != 1 || got[0] != raw {
		t.Fatalf("transport got %#v, want raw markers", got)
	}
	sess, err := b.store.Load("qq:g:100")
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.Messages) != 2 {
		t.Fatalf("messages = %d", len(sess.Messages))
	}
	if got := sess.Messages[1].Content; got != "再骂就进小黑屋" {
		t.Errorf("stored reply = %q, want markers stripped", got)
	}
}

// gamePlatform is a fakePlatform that reports a bot-peer game in progress.
type gamePlatform struct {
	*fakePlatform
	peer   int64
	active bool
}

func (g *gamePlatform) GamePeer(string) (int64, bool) { return g.peer, g.active }

// TestHandleKeepsPeerMentionDuringGame: a later guess may lose the [at:QQ]
// prefix; the engine restores it so the peer actually receives the command.
func TestHandleKeepsPeerMentionDuringGame(t *testing.T) {
	const raw = "/我猜单词是 crane"
	b, fp := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"` + raw + `"}}]}`))
	})
	p := &gamePlatform{fakePlatform: fp, peer: 3889001246, active: true}
	b.handle(p, &core.Message{
		SessionKey: "qq:g:100", UserID: "2232095290", UserName: "张氏",
		Content: "在吗", ReplyCtx: "ctx",
	})

	const want = "[at:3889001246] /我猜单词是 crane"
	if got := p.messages(); len(got) != 1 || got[0] != want {
		t.Fatalf("sent = %#v, want %q", got, want)
	}
	sess, err := b.store.Load("qq:g:100")
	if err != nil {
		t.Fatal(err)
	}
	if got := sess.Messages[1].Content; got != want {
		t.Errorf("stored reply = %q, want %q", got, want)
	}
}

func TestEnsureGameMention(t *testing.T) {
	fp := &fakePlatform{}
	g := &gamePlatform{fakePlatform: fp, peer: 3889001246, active: true}

	if got := ensureGameMention(g, "qq:g:100", "/我猜单词是 crane"); got != "[at:3889001246] /我猜单词是 crane" {
		t.Errorf("bare command = %q", got)
	}
	const addressed = "[at:3889001246] /我猜单词是 crane"
	if got := ensureGameMention(g, "qq:g:100", addressed); got != addressed {
		t.Errorf("already addressed = %q", got)
	}
	if got := ensureGameMention(g, "qq:g:100", "本鲸认输 🐋"); got != "本鲸认输 🐋" {
		t.Errorf("chatter = %q", got)
	}
	off := &gamePlatform{fakePlatform: fp, peer: 3889001246, active: false}
	if got := ensureGameMention(off, "qq:g:100", "/猜单词"); got != "/猜单词" {
		t.Errorf("no game = %q", got)
	}
}

func TestGameCommandOnly(t *testing.T) {
	fp := &fakePlatform{}
	g := &gamePlatform{fakePlatform: fp, peer: 3889001246, active: true}
	off := &gamePlatform{fakePlatform: fp, peer: 3889001246, active: false}

	cases := []struct {
		name, in, want string
		p              core.Platform
	}{
		{"analysis then mention", "R、A、T 都在，位置都不对 🐋\n\n[at:3889001246] /我猜单词是 trace", "[at:3889001246] /我猜单词是 trace", g},
		{"analysis then bare command", "S、E 不在\n/我猜单词是 crane", "/我猜单词是 crane", g},
		{"inline mention", "A、R 在词里 [at:3889001246] /我猜单词是 ratio", "[at:3889001246] /我猜单词是 ratio", g},
		{"inline bare command", "本鲸换个方向 /我猜单词是 ratio", "/我猜单词是 ratio", g},
		{"chatter", "本鲸认输，这词真不熟 🐋", "本鲸认输，这词真不熟 🐋", g},
		{"no game", "分析\n/我猜单词是 crane", "分析\n/我猜单词是 crane", off},
	}
	for _, tc := range cases {
		if got := gameCommandOnly(tc.p, "qq:g:100", tc.in); got != tc.want {
			t.Errorf("%s = %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestShouldVoiceStaysTextDuringGame(t *testing.T) {
	b, fp := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.tts = media.NewTTS("k", "http://127.0.0.1:1", "v")
	b.cfg.TTS.Enabled = true
	b.cfg.TTS.Probability = 100

	msg := &core.Message{SessionKey: "qq:g:100"}
	if !b.shouldVoice(fp, msg, "好啊") {
		t.Fatal("expected voice outside a game")
	}
	g := &gamePlatform{fakePlatform: fp, peer: 3889001246, active: true}
	if b.shouldVoice(g, msg, "好啊") {
		t.Fatal("voice must stay off during a game")
	}
}

// TestHandleDigestKeepsItsOwnSpeakerHeads: a flushed backlog already labels
// every line, so the triggering user's name must not be prepended again.
func TestHandleDigestKeepsItsOwnSpeakerHeads(t *testing.T) {
	var last map[string]any
	handler := func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		msgs := body["messages"].([]any)
		last = msgs[len(msgs)-1].(map[string]any)
		w.Write([]byte(`{"choices":[{"message":{"content":"好"}}]}`))
	}
	b, p := newTestBot(t, handler)
	digest := digestPrefix + "：\n\n李四(3184546563): 在吗"
	b.handle(p, &core.Message{
		SessionKey: "qq:g:100", UserID: "2232095290", UserName: "张氏",
		Content: digest, ReplyCtx: "ctx",
	})

	content, _ := last["content"].(string)
	if strings.Contains(content, "张氏(2232095290): "+digestPrefix) {
		t.Errorf("backlog re-attributed to the trigger: %q", content)
	}
	if !strings.HasSuffix(content, " "+digest) {
		t.Errorf("digest not passed through verbatim: %q", content)
	}
}

func TestReloadCommandRefreshesPrompts(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	})
	b.cfg.QQ.AdminIDs = "2232095290"
	if err := os.WriteFile(filepath.Join(b.cfg.Chat.PromptsDir, "personas", "新角色.md"),
		[]byte("NEW PERSONA"), 0o644); err != nil {
		t.Fatal(err)
	}

	msg := &core.Message{SessionKey: "qq:g:100", UserID: "2232095290",
		UserName: "张氏", Content: "/reload", ReplyCtx: "ctx"}
	b.handle(p, msg)

	if _, ok := b.prompts.Personas["新角色"]; !ok {
		t.Fatalf("persona not reloaded: %v", b.prompts.PersonaNames())
	}
	if got := strings.Join(p.messages(), "\n"); !strings.Contains(got, "提示词已重载") {
		t.Errorf("reply = %q", got)
	}

	// Non-admins are turned away and nothing is swapped.
	other, p2 := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	msg.UserID = "111"
	other.handle(p2, msg)
	if got := strings.Join(p2.messages(), "\n"); !strings.Contains(got, "只有管理员") {
		t.Errorf("reply = %q", got)
	}
}

func TestHelpAndStatusCommands(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	msg := &core.Message{SessionKey: "qq:g:100", UserID: "111", UserName: "路人",
		Content: "/help", ReplyCtx: "ctx"}
	b.handle(p, msg)
	if got := strings.Join(p.messages(), "\n"); !strings.Contains(got, "/new") || strings.Contains(got, "/mute <QQ>") {
		t.Errorf("help = %q", got)
	}

	b.cfg.QQ.AdminIDs = "2232095290"
	msg.UserID = "2232095290"
	msg.Content = "/help"
	b.handle(p, msg)
	if got := strings.Join(p.messages(), "\n"); !strings.Contains(got, "/mute <QQ>") {
		t.Errorf("admin help = %q", got)
	}

	msg.Content = "/status"
	b.handle(p, msg)
	if got := strings.Join(p.messages(), "\n"); !strings.Contains(got, "人设") || !strings.Contains(got, "消息") {
		t.Errorf("status = %q", got)
	}
}

func TestTTSCommandTogglesSessionVoice(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.tts = media.NewTTS("k", "http://127.0.0.1:1", "v")
	b.cfg.TTS.Enabled = true

	msg := &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "u",
		Content: "/tts off", ReplyCtx: "ctx"}
	b.handle(p, msg)
	sess, err := b.store.Load("qq:g:100")
	if err != nil {
		t.Fatal(err)
	}
	if !sess.VoiceOff {
		t.Fatalf("voice should be off: %+v", sess)
	}

	msg.Content = "/tts on"
	b.handle(p, msg)
	sess, err = b.store.Load("qq:g:100")
	if err != nil {
		t.Fatal(err)
	}
	if sess.VoiceOff {
		t.Fatal("voice should be back on")
	}

	msg.Content = "/tts"
	b.handle(p, msg)
	if got := p.messages(); !strings.Contains(got[len(got)-1], "语音：开") {
		t.Errorf("tts status = %q", got[len(got)-1])
	}
}

func TestCompressCommandForcesSummary(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"旧对话摘要"}}]}`))
	})
	b.compressor = &chat.Compressor{Summarizer: b.client, MaxTokens: 1 << 20,
		KeepRecent: 4, SummaryMaxChars: 100}
	sess, err := b.store.NewSession("qq:g:100", "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		sess.Messages = append(sess.Messages, chat.Msg{Role: "user", Content: "m" + strconv.Itoa(i)})
	}
	if err := b.store.Save(sess); err != nil {
		t.Fatal(err)
	}

	msg := &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "u",
		Content: "/compress", ReplyCtx: "ctx"}
	b.handle(p, msg)

	got, err := b.store.Load("qq:g:100")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 4 || got.Summary != "旧对话摘要" {
		t.Fatalf("session = %+v", got)
	}
	if last := p.messages()[len(p.messages())-1]; !strings.Contains(last, "压好了") {
		t.Errorf("reply = %q", last)
	}
}

type mutePlatform struct {
	*fakePlatform
	muted, unmuted string
}

func (m *mutePlatform) Mute(_ context.Context, _ any, userID string, _ int) error {
	m.muted = userID
	return nil
}

func (m *mutePlatform) Unmute(_ context.Context, _ any, userID string) error {
	m.unmuted = userID
	return nil
}

func TestMuteCommandsUsePlatformModerator(t *testing.T) {
	b, _ := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.cfg.QQ.AdminIDs = "2232095290"
	p := &mutePlatform{fakePlatform: &fakePlatform{}}
	msg := &core.Message{SessionKey: "qq:g:100", UserID: "2232095290", UserName: "张氏",
		Content: "/mute 3432346905 5", ReplyCtx: "ctx"}
	b.handle(p, msg)
	if p.muted != "3432346905" {
		t.Fatalf("muted = %q", p.muted)
	}

	msg.Content = "/unmute 3432346905"
	b.handle(p, msg)
	if p.unmuted != "3432346905" {
		t.Fatalf("unmuted = %q", p.unmuted)
	}

	msg.UserID = "111"
	msg.Content = "/mute 1"
	p.muted = ""
	b.handle(p, msg)
	if p.muted != "" {
		t.Fatal("non-admin muted someone")
	}
}

func TestHelpDetail(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.cfg.QQ.AdminIDs = "2232095290"
	msg := &core.Message{SessionKey: "qq:g:100", UserID: "2232095290", UserName: "张氏",
		Content: "/help mute", ReplyCtx: "ctx"}
	b.handle(p, msg)
	got := p.messages()[len(p.messages())-1]
	if !strings.Contains(got, "用法：/mute") || !strings.Contains(got, "只在开了管理的群") {
		t.Errorf("detail = %q", got)
	}

	// A non-admin cannot see admin-only help entries.
	msg.UserID = "111"
	msg.Content = "/help mute"
	b.handle(p, msg)
	if got := p.messages()[len(p.messages())-1]; !strings.Contains(got, "没有这条命令") {
		t.Errorf("non-admin detail = %q", got)
	}

	// Private chats hide group-only commands.
	msg.UserID = "2232095290"
	msg.SessionKey = "qq:2232095290"
	msg.Content = "/help"
	b.handle(p, msg)
	if got := p.messages()[len(p.messages())-1]; strings.Contains(got, "/game") || !strings.Contains(got, "/new") {
		t.Errorf("private help = %q", got)
	}
}

func TestBotsHintTravelsInUserMessage(t *testing.T) {
	var gotBody map[string]any
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &gotBody)
		w.Write([]byte(`{"choices":[{"message":{"content":"嗯"}}]}`))
	})
	p.botsHint = "[本群其他机器人：幽幽子(3889001246)「/猜成语」]"

	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "2232095290",
		UserName: "张氏", Content: "开一局", ReplyCtx: "ctx"})

	msgs := gotBody["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)["content"].(string)
	if !strings.Contains(last, "幽幽子(3889001246)「/猜成语」") {
		t.Errorf("hint missing from current message: %q", last)
	}
	if !strings.HasSuffix(last, " 张氏(2232095290): 开一局") {
		t.Errorf("hint must sit before the speaker line: %q", last)
	}

	// Private chats have no group bots to talk about.
	b.handle(p, &core.Message{SessionKey: "qq:2232095290", UserID: "2232095290",
		UserName: "张氏", Content: "在吗", ReplyCtx: "ctx"})
	msgs = gotBody["messages"].([]any)
	last = msgs[len(msgs)-1].(map[string]any)["content"].(string)
	if strings.Contains(last, "幽幽子") {
		t.Errorf("private message must not carry the group hint: %q", last)
	}
}

func TestAbsCommandShowsGroupSummary(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	sess, err := b.store.Load("qq:g:100")
	if err != nil {
		t.Fatal(err)
	}
	sess.Summary = "大家在聊猜成语，张氏连输三局。"
	if err := b.store.Save(sess); err != nil {
		t.Fatal(err)
	}

	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "u",
		Content: "/abs", ReplyCtx: "ctx"})
	if got := strings.Join(p.messages(), "\n"); !strings.Contains(got, "张氏连输三局") {
		t.Errorf("/abs = %q", got)
	}

	// No summary yet.
	b.handle(p, &core.Message{SessionKey: "qq:g:200", UserID: "1", UserName: "u",
		Content: "/abs", ReplyCtx: "ctx"})
	if got := strings.Join(p.messages(), "\n"); !strings.Contains(got, "还没有摘要") {
		t.Errorf("empty /abs = %q", got)
	}

	// Private chats have no group summary.
	b.cfg.QQ.AdminIDs = "2232095290"
	b.handle(p, &core.Message{SessionKey: "qq:2232095290", UserID: "2232095290", UserName: "张氏",
		Content: "/abs", ReplyCtx: "ctx"})
	if got := strings.Join(p.messages(), "\n"); !strings.Contains(got, "只在群聊") {
		t.Errorf("private /abs = %q", got)
	}
}

func TestForgetLastFactIsNotResurrected(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})

	// An old session snapshot still carries the fact; the chat-level file is
	// empty because /forget removed everything.
	sess, err := b.store.Load("qq:g:100")
	if err != nil {
		t.Fatal(err)
	}
	sess.Facts = []string{"张氏是爹"}
	if err := b.store.Save(sess); err != nil {
		t.Fatal(err)
	}
	if err := b.store.SaveFacts("qq:g:100", nil); err != nil {
		t.Fatal(err)
	}

	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "u",
		Content: "/facts", ReplyCtx: "ctx"})
	if got := strings.Join(p.messages(), "\n"); !strings.Contains(got, "还没有长期记忆") {
		t.Errorf("/facts = %q, want the stale fact gone", got)
	}
}

type fakeSinger struct {
	songs    []string
	cached   map[string]bool
	rendered chan string
	err      error
}

func (f *fakeSinger) Songs() []string { return f.songs }

func (f *fakeSinger) Cached(name string) bool { return f.cached[name] }

func (f *fakeSinger) Render(_ context.Context, name string) ([]byte, error) {
	if f.rendered != nil {
		f.rendered <- name
	}
	if f.err != nil {
		return nil, f.err
	}
	return []byte("mp3-data"), nil
}

func TestSingCommandListsNumberedSongs(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.cfg.QQ.AdminIDs = "1"
	b.singer = &fakeSinger{songs: []string{"小星星", "两只老虎"}, cached: map[string]bool{"小星星": true}}

	msg := &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "u",
		Content: "/sing", ReplyCtx: "ctx"}
	b.handle(p, msg)
	got := p.messages()[len(p.messages())-1]
	if !strings.Contains(got, "1. 小星星（已生成）") || !strings.Contains(got, "2. 两只老虎") {
		t.Errorf("/sing list = %q", got)
	}
	if strings.Contains(got, "不会唱") {
		t.Errorf("/sing list should not mention 不会唱: %q", got)
	}
}

func TestSingCommandByIndex(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	done := make(chan string, 1)
	b.cfg.QQ.AdminIDs = "1"
	b.singer = &fakeSinger{songs: []string{"小星星", "两只老虎"}, rendered: done}

	msg := &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "u",
		Content: "/sing 2", ReplyCtx: "ctx"}
	b.handle(p, msg)
	if got := p.messages()[0]; !strings.Contains(got, "两只老虎") {
		t.Fatalf("ack = %q", got)
	}
	select {
	case name := <-done:
		if name != "两只老虎" {
			t.Fatalf("rendered %q", name)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("render was not called")
	}
}

func TestSingUnknownFallsThroughToAddSong(t *testing.T) {
	var body string
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		w.Write([]byte(`{"choices":[{"message":{"content":"我去找找谱子"}}]}`))
	})
	b.cfg.QQ.AdminIDs = "1"
	b.singer = &fakeSinger{songs: []string{"小星星"}}

	msg := &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "u",
		Content: "/sing 学猫叫", ReplyCtx: "ctx"}
	b.handle(p, msg)

	if !strings.Contains(body, "简谱") || !strings.Contains(body, "add_song") {
		t.Errorf("model request missing add-song instruction: %q", body)
	}
	if got := p.messages(); len(got) == 0 || got[len(got)-1] != "我去找找谱子" {
		t.Errorf("replies = %#v", got)
	}
}
func TestSingRendersAndSendsAudio(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	done := make(chan string, 1)
	b.cfg.QQ.AdminIDs = "1"
	b.singer = &fakeSinger{songs: []string{"小星星"}, rendered: done}

	msg := &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "u",
		Content: "/sing 小星星", ReplyCtx: "ctx"}
	b.handle(p, msg)

	select {
	case name := <-done:
		if name != "小星星" {
			t.Fatalf("rendered %q, want 小星星", name)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("render was not called")
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		p.mu.Lock()
		audio, format := p.audio, p.format
		p.mu.Unlock()
		if len(audio) > 0 {
			if string(audio) != "mp3-data" || format != "mp3" {
				t.Fatalf("sent audio %q format %q", audio, format)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("audio was not sent")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSingCooldown(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.cfg.QQ.AdminIDs = "1"
	b.singer = &fakeSinger{songs: []string{"小星星"}}
	b.singLast = map[string]time.Time{"qq:g:100": time.Now()}

	msg := &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "u",
		Content: "/sing 小星星", ReplyCtx: "ctx"}
	b.handle(p, msg)
	if got := p.messages(); !strings.Contains(got[len(got)-1], "刚唱过") {
		t.Errorf("cooldown = %q", got[len(got)-1])
	}
}

func TestAddSongToolNeedsAdminAndRejectsDuplicates(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.cfg.QQ.AdminIDs = "2232095290"
	b.songFile = filepath.Join(t.TempDir(), "songs.json")
	args := `{"name":"测试歌","bpm":120,"notes":[{"midi":60,"beats":1,"lyric":"一"},{"midi":62,"beats":1,"lyric":"二"}]}`
	tc := llm.ToolCall{Name: "add_song", Arguments: args}

	if out := b.runTool(context.Background(), tc, p, nil, "qq:g:1", "999"); !strings.Contains(out, "管理员") {
		t.Fatalf("non-admin out = %q", out)
	}
	out := b.runTool(context.Background(), tc, p, nil, "qq:g:1", "2232095290")
	if !strings.Contains(out, "加好了") || !strings.Contains(out, "测试歌") {
		t.Fatalf("add out = %q", out)
	}
	if out := b.runTool(context.Background(), tc, p, nil, "qq:g:1", "2232095290"); !strings.Contains(out, "已经有") {
		t.Fatalf("duplicate out = %q", out)
	}
}

func TestSingRejectsNonAdmin(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("non-admin /sing should not reach the model")
	})
	b.cfg.QQ.AdminIDs = "999"
	b.singer = &fakeSinger{songs: []string{"小星星"}}

	msg := &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "u",
		Content: "/sing 小星星", ReplyCtx: "ctx"}
	b.handle(p, msg)
	if got := p.messages()[len(p.messages())-1]; !strings.Contains(got, "只有管理员") {
		t.Fatalf("reply = %q", got)
	}
}

type fakeOMR struct {
	xml []byte
	err error
}

func (f fakeOMR) MusicXML(_ context.Context, imagePath string) ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	if _, err := os.Stat(imagePath); err != nil {
		return nil, err
	}
	return f.xml, nil
}

const testOMRXML = `<?xml version="1.0"?>
<score-partwise version="3.1">
  <work><work-title>1=A4</work-title></work>
  <part-list><score-part id="P1"><part-name>Melody</part-name></score-part></part-list>
  <part id="P1">
    <measure number="1">
      <attributes><divisions>4</divisions></attributes>
      <note><pitch><step>C</step><octave>4</octave></pitch><duration>4</duration>
        <lyric number="1"><text>梦</text></lyric></note>
      <note><pitch><step>D</step><octave>4</octave></pitch><duration>8</duration>
        <lyric number="1"><text>中</text></lyric></note>
    </measure>
  </part>
</score-partwise>`

func TestOMRJianpuToolAddsSong(t *testing.T) {
	b, _ := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.cfg.QQ.AdminIDs = "1"
	b.songFile = filepath.Join(t.TempDir(), "songs.json")
	b.dolce = fakeOMR{xml: []byte(testOMRXML)}

	var img bytes.Buffer
	src := image.NewRGBA(image.Rect(0, 0, 2, 2))
	src.Set(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(&img, src); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(img.Bytes())
	}))
	defer srv.Close()

	args := `{"url":"` + srv.URL + `/score.png","title":"测试歌","bpm":65}`
	out := b.runTool(context.Background(), llm.ToolCall{Name: "omr_jianpu", Arguments: args}, nil, nil, "qq:g:100", "1")
	if !strings.Contains(out, "识谱完成") || !strings.Contains(out, "测试歌") {
		t.Fatalf("out = %q", out)
	}

	data, err := os.ReadFile(b.songFile)
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Songs []sing.Song `json:"songs"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Songs) != 1 || f.Songs[0].Name != "测试歌" || len(f.Songs[0].Notes) != 2 {
		t.Fatalf("songs = %+v", f.Songs)
	}
	if got := f.Songs[0].Notes[0].MIDI; got != 69 {
		t.Fatalf("first midi = %d, want 69 (1=A4)", got)
	}
	if got := f.Songs[0].BPM; got != 65 {
		t.Fatalf("bpm = %v, want 65", got)
	}
}

func TestOMRJianpuToolNeedsAdmin(t *testing.T) {
	b, _ := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.cfg.QQ.AdminIDs = "1"
	b.songFile = filepath.Join(t.TempDir(), "songs.json")
	b.dolce = fakeOMR{xml: []byte(testOMRXML)}

	out := b.runTool(context.Background(), llm.ToolCall{Name: "omr_jianpu", Arguments: `{"url":"http://example.com/a.png"}`}, nil, nil, "qq:g:100", "2")
	if !strings.Contains(out, "只有管理员") {
		t.Fatalf("out = %q", out)
	}
}

func TestOMRJianpuToolWithoutDolce(t *testing.T) {
	b, _ := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.cfg.QQ.AdminIDs = "1"
	b.songFile = filepath.Join(t.TempDir(), "songs.json")

	out := b.runTool(context.Background(), llm.ToolCall{Name: "omr_jianpu", Arguments: `{"url":"http://example.com/a.png"}`}, nil, nil, "qq:g:100", "1")
	if !strings.Contains(out, "识谱工具没配置") {
		t.Fatalf("out = %q", out)
	}
}

func TestParseScoreHeader(t *testing.T) {
	cases := []struct {
		in  string
		key string
		bpm float64
	}{
		{"1=A ♩=65", "1=A", 65},
		{"调号 1=G，速度 80", "1=G", 80},
		{"1=C4 72", "1=C", 72},
		{"1=Bb 96", "1=Bb", 96},
		{"none", "", 0},
	}
	for _, c := range cases {
		key, bpm := parseScoreHeader(c.in)
		if key != c.key || bpm != c.bpm {
			t.Fatalf("parseScoreHeader(%q) = (%q, %v), want (%q, %v)", c.in, key, bpm, c.key, c.bpm)
		}
	}
}

func TestSingAsksWhichVersionForSameTitle(t *testing.T) {
	b, p := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.cfg.QQ.AdminIDs = "1"
	dir := t.TempDir()
	path := filepath.Join(dir, "songs.json")
	data := `{"songs":[
	  {"name":"白月光","artist":"张信哲","bpm":80,"notes":[{"midi":60,"beats":1,"lyric":"白"}]},
	  {"name":"白月光","artist":"某歌手","bpm":80,"notes":[{"midi":62,"beats":1,"lyric":"月"}]}
	]}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sing.InitCatalog(path); err != nil {
		t.Fatal(err)
	}
	defer sing.InitCatalog("")
	done := make(chan string, 1)
	b.singer = &fakeSinger{songs: sing.Songs(), rendered: done}

	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "u",
		Content: "/sing 白月光", ReplyCtx: "ctx"})
	got := p.messages()[len(p.messages())-1]
	if !strings.Contains(got, "白月光 - 张信哲") || !strings.Contains(got, "白月光 - 某歌手") {
		t.Fatalf("ambiguous reply = %q", got)
	}
	select {
	case name := <-done:
		t.Fatalf("ambiguous title should not render, got %q", name)
	default:
	}

	b.handle(p, &core.Message{SessionKey: "qq:g:100", UserID: "1", UserName: "u",
		Content: "/sing 白月光 张信哲", ReplyCtx: "ctx"})
	select {
	case name := <-done:
		if name != "白月光 - 张信哲" {
			t.Fatalf("rendered %q", name)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("render was not called")
	}
}

func TestOMRJianpuToolUsesLastImage(t *testing.T) {
	b, _ := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.cfg.QQ.AdminIDs = "1"
	b.songFile = filepath.Join(t.TempDir(), "songs.json")
	b.dolce = fakeOMR{xml: []byte(testOMRXML)}

	var img bytes.Buffer
	src := image.NewRGBA(image.Rect(0, 0, 2, 2))
	if err := png.Encode(&img, src); err != nil {
		t.Fatal(err)
	}
	b.rememberImages("qq:g:100", []core.ImageAttachment{{MimeType: "image/png", Data: img.Bytes()}})

	out := b.runTool(context.Background(), llm.ToolCall{Name: "omr_jianpu", Arguments: `{"url":"last","title":"附件歌","bpm":60}`}, nil, nil, "qq:g:100", "1")
	if !strings.Contains(out, "识谱完成") || !strings.Contains(out, "附件歌") {
		t.Fatalf("out = %q", out)
	}
}

func TestOMRJianpuToolWithoutImage(t *testing.T) {
	b, _ := newTestBot(t, func(w http.ResponseWriter, r *http.Request) {})
	b.cfg.QQ.AdminIDs = "1"
	b.songFile = filepath.Join(t.TempDir(), "songs.json")
	b.dolce = fakeOMR{xml: []byte(testOMRXML)}

	out := b.runTool(context.Background(), llm.ToolCall{Name: "omr_jianpu", Arguments: `{"url":"last"}`}, nil, nil, "qq:g:100", "1")
	if !strings.Contains(out, "没收到过图片") {
		t.Fatalf("out = %q", out)
	}
}

func TestSanityTranspose(t *testing.T) {
	at := func(m ...int) sing.Song {
		var s sing.Song
		for _, x := range m {
			s.Notes = append(s.Notes, sing.Note{MIDI: x, Beats: 1, Lyric: "啊"})
		}
		return s
	}
	if got := sanityTranspose(at(60, 67, 77)); got != 0 {
		t.Fatalf("normal song shifted: %d", got)
	}
	if got := sanityTranspose(at(70, 82, 89)); got != -12 {
		t.Fatalf("ceiling song: got %d want -12", got)
	}
	if got := sanityTranspose(at(76, 78, 80)); got != -12 {
		t.Fatalf("high median: got %d want -12", got)
	}
	if got := sanityTranspose(sing.Song{}); got != 0 {
		t.Fatalf("empty: %d", got)
	}
}

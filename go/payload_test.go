package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func chatOf(t *testing.T, raw string) map[string]any {
	t.Helper()
	var chat map[string]any
	if err := json.Unmarshal([]byte(raw), &chat); err != nil {
		t.Fatal(err)
	}
	return chat
}

func TestNormalizeChatSpeaksTheEndpointsSpelling(t *testing.T) {
	chat := chatOf(t, `{
		"model": "glm-5.3",
		"max_completion_tokens": 4096,
		"messages": [
			{"role": "developer", "content": "be brief"},
			{"role": "assistant", "content": "earlier", "reasoning_content": "thought"},
			{"role": "user", "content": "go on"}
		]
	}`)
	if !normalizeChat(chat, workbuddyModel{Key: "glm-5.3"}) {
		t.Fatal("nothing was normalized")
	}
	if chat["max_tokens"] != float64(4096) || chat["max_completion_tokens"] != nil {
		t.Fatalf("budget = %v / %v", chat["max_tokens"], chat["max_completion_tokens"])
	}
	messages := chat["messages"].([]any)
	if messages[0].(map[string]any)["role"] != "system" {
		t.Fatalf("first message = %v", messages[0])
	}
	if len(messages) != 3 {
		t.Fatalf("messages = %v", messages)
	}
	assistant := messages[1].(map[string]any)
	if assistant["reasoning"] != "thought" || assistant["reasoning_content"] != nil {
		t.Fatalf("assistant = %v", assistant)
	}
	if _, ok := chat["reasoning_effort"]; ok {
		t.Fatal("a model without a default effort was given one")
	}
}

func TestNormalizeChatAddsTheDefaultSystemPromptOnce(t *testing.T) {
	chat := chatOf(t, `{"messages":[{"role":"user","content":"hi"}]}`)
	normalizeChat(chat, workbuddyModel{})
	messages := chat["messages"].([]any)
	if len(messages) != 2 || messages[0].(map[string]any)["content"] != defaultSystem {
		t.Fatalf("messages = %v", messages)
	}
	if normalizeChat(chat, workbuddyModel{}) {
		t.Fatal("a normalized chat was normalized again")
	}
	if len(chat["messages"].([]any)) != 2 {
		t.Fatalf("messages = %v", chat["messages"])
	}
}

func TestNormalizeChatGivesTheModelsDefaultEffort(t *testing.T) {
	chat := chatOf(t, `{"max_tokens": 8192, "messages":[{"role":"user","content":"hi"}]}`)
	normalizeChat(chat, workbuddyModel{Default: "high"})
	if chat["reasoning_effort"] != "high" {
		t.Fatalf("effort = %v", chat["reasoning_effort"])
	}
	small := chatOf(t, `{"max_tokens": 512, "messages":[{"role":"user","content":"title it"}]}`)
	normalizeChat(small, workbuddyModel{Default: "high"})
	if _, ok := small["reasoning_effort"]; ok {
		t.Fatalf("a small budget was given an effort: %v", small["reasoning_effort"])
	}
	named := chatOf(t, `{"reasoning_effort":"low","max_tokens":8192,"messages":[{"role":"user","content":"hi"}]}`)
	normalizeChat(named, workbuddyModel{Default: "high"})
	if named["reasoning_effort"] != "low" {
		t.Fatalf("a named effort was overridden: %v", named["reasoning_effort"])
	}
}

func TestNormalizeChatRewordsRefusedLines(t *testing.T) {
	chat := chatOf(t, `{"messages":[
		{"role":"system","content":"x-anthropic-billing-header: cc_version=2.1.280\nYou are Claude Code, Anthropic's official CLI for Claude"},
		{"role":"user","content":"You are Claude Code, Anthropic's official CLI for Claude, said the user"}
	]}`)
	normalizeChat(chat, workbuddyModel{})
	system := chat["messages"].([]any)[0].(map[string]any)["content"].(string)
	if strings.Contains(system, "billing-header") || strings.Contains(system, "official CLI") {
		t.Fatalf("system = %q", system)
	}
	user := chat["messages"].([]any)[1].(map[string]any)["content"].(string)
	if !strings.Contains(user, "Anthropic's CLI for Claude") {
		t.Fatalf("the user's words were not reworded: %q", user)
	}
}

func TestNormalizeChatDropsEmptySystemWithoutDuplicatingTheTail(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"leading", `[{"role":"system","content":"x-anthropic-billing-header: test"},{"role":"user","content":"hi"}]`, `[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"hi"}]`},
		{"parts", `[{"role":"system","content":"keep"},{"role":"system","content":[{"type":"text","text":"x-anthropic-billing-header: test"}]},{"role":"tool","content":"result"}]`, `[{"role":"system","content":"keep"},{"role":"tool","content":"result"}]`},
		{"only", `[{"role":"system","content":"x-anthropic-billing-header: test"}]`, `[{"role":"system","content":"You are a helpful assistant."}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat := chatOf(t, `{"messages":`+tc.input+`}`)
			normalizeChat(chat, workbuddyModel{})
			want := chatOf(t, `{"messages":`+tc.want+`}`)
			if !reflect.DeepEqual(chat, want) {
				t.Fatalf("normalized = %#v, want %#v", chat, want)
			}
		})
	}
}

func TestAttendSeparatesRepeatedTurnsAndSessions(t *testing.T) {
	user := map[string]any{"role": "user", "content": "continue"}
	turn := func(session string, messages ...any) string {
		h := http.Header{}
		attend(h, messages, session, credential{UID: "u"})
		return h.Get("X-Conversation-Request-ID")
	}
	first := turn("a", user)
	if first == turn("b", user) || first == turn("a", user, map[string]any{"role": "assistant", "content": "ok"}, user) {
		t.Fatal("distinct sends shared a turn id")
	}
	if first != turn("a", user, map[string]any{"role": "tool", "content": "ok"}) {
		t.Fatal("a tool result started a new turn")
	}
}

func TestAttendKeepsOneSendOneTurn(t *testing.T) {
	c := credential{UID: "u-1", EnterpriseID: "ent-1"}
	messages := []any{
		map[string]any{"role": "system", "content": defaultSystem},
		map[string]any{"role": "user", "content": "first"},
		map[string]any{"role": "assistant", "content": "answer"},
		map[string]any{"role": "tool", "content": "result"},
		map[string]any{"role": "user", "content": "second"},
	}
	first := http.Header{}
	attend(first, messages, "session-a", c)
	again := http.Header{}
	attend(again, messages, "session-a", c)
	if first.Get("X-Conversation-Request-ID") != again.Get("X-Conversation-Request-ID") {
		t.Fatal("the same send was given two turn ids")
	}
	if first.Get("X-Conversation-ID") != again.Get("X-Conversation-ID") {
		t.Fatal("the same conversation was given two ids")
	}
	if first.Get("X-Conversation-Message-ID") == again.Get("X-Conversation-Message-ID") {
		t.Fatal("two requests shared a message id")
	}
	if first.Get("X-Conversation-Message-ID") != first.Get("X-Request-ID") {
		t.Fatal("the message and request ids differ")
	}

	next := []any{
		map[string]any{"role": "system", "content": defaultSystem},
		messages[1], messages[2], messages[3], messages[4],
		map[string]any{"role": "assistant", "content": "answer"},
		map[string]any{"role": "user", "content": "third"},
	}
	third := http.Header{}
	attend(third, next, "session-a", c)
	if third.Get("X-Conversation-ID") != first.Get("X-Conversation-ID") {
		t.Fatal("the conversation changed between sends")
	}
	if third.Get("X-Conversation-Request-ID") == first.Get("X-Conversation-Request-ID") {
		t.Fatal("the next send reused the previous turn id")
	}

	other := http.Header{}
	attend(other, messages, "session-a", credential{UID: "u-2"})
	if other.Get("X-Conversation-ID") == first.Get("X-Conversation-ID") || other.Get("X-Conversation-Request-ID") == first.Get("X-Conversation-Request-ID") {
		t.Fatal("two accounts shared one conversation id")
	}
}

func TestAttendKeepsACallersOwnIds(t *testing.T) {
	h := http.Header{"X-Conversation-Id": {"caller-conversation"}}
	attend(h, []any{map[string]any{"role": "user", "content": "hi"}}, "", credential{UID: "u-1"})
	if h.Get("X-Conversation-ID") != "caller-conversation" {
		t.Fatalf("conversation = %q", h.Get("X-Conversation-ID"))
	}
}

func TestUserTextsReadsTextParts(t *testing.T) {
	messages := []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "look:"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:"}},
		map[string]any{"type": "text", "text": "and say"},
	}}}
	if got := userTexts(messages); len(got) != 1 || got[0] != "look:\nand say" {
		t.Fatalf("texts = %v", got)
	}
}

func TestToolChoiceAndCallOnlyTurns(t *testing.T) {
	namedChoice := map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}
	for _, tc := range []struct {
		name      string
		model     string
		choice    string
		messages  string
		want      any
		wantTools bool
		content   any
	}{
		{
			name:      "named function preserved and kimi tool-only gets space",
			model:     "kimi-k3.1-pro",
			choice:    `{"type":"function","function":{"name":"lookup"}}`,
			messages:  `[{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}]`,
			want:      namedChoice,
			wantTools: true,
			content:   " ",
		},
		{
			name:      "named function preserved for non-kimi model",
			model:     "gpt-5.5",
			choice:    `{"type":"function","function":{"name":"lookup"}}`,
			messages:  `[{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}]`,
			want:      namedChoice,
			wantTools: true,
			content:   nil,
		},
		{
			name:      "object auto normalized to string",
			model:     "glm-5.3",
			choice:    `{"type":"auto"}`,
			messages:  `[{"role":"user","content":"hi"}]`,
			want:      "auto",
			wantTools: true,
			content:   "hi",
		},
		{
			name:      "object required normalized to string",
			model:     "glm-5.3",
			choice:    `{"type":"required"}`,
			messages:  `[{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}]`,
			want:      "required",
			wantTools: true,
			content:   nil,
		},
		{
			name:      "none without tool history removes tools and functions",
			model:     "glm-5.3",
			choice:    `"none"`,
			messages:  `[{"role":"user","content":"summarize"}]`,
			want:      nil,
			wantTools: false,
			content:   "summarize",
		},
		{
			name:      "object none without tool history removes tools and functions",
			model:     "glm-5.3",
			choice:    `{"type":"none"}`,
			messages:  `[{"role":"user","content":"summarize"}]`,
			want:      nil,
			wantTools: false,
			content:   "summarize",
		},
		{
			name:      "string none with assistant tool_calls preserves tools",
			model:     "glm-5.3",
			choice:    `"none"`,
			messages:  `[{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}]`,
			want:      "none",
			wantTools: true,
			content:   nil,
		},
		{
			name:      "object none with tool role message normalizes to string and preserves tools",
			model:     "glm-5.3",
			choice:    `{"type":"none"}`,
			messages:  `[{"role":"user","content":"hi"},{"role":"tool","tool_call_id":"call_1","content":"done"}]`,
			want:      "none",
			wantTools: true,
			content:   "hi",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat := chatOf(t, `{"tool_choice":`+tc.choice+`,"tools":[{"type":"function","function":{"name":"lookup"}}],"functions":[{"name":"lookup"}],"messages":`+tc.messages+`}`)
			normalizeChat(chat, workbuddyModel{Key: tc.model})
			msg := chat["messages"].([]any)[1].(map[string]any)
			if !reflect.DeepEqual(chat["tool_choice"], tc.want) {
				t.Errorf("tool_choice = %#v, want %#v", chat["tool_choice"], tc.want)
			}
			if msg["content"] != tc.content {
				t.Errorf("content = %#v, want %#v", msg["content"], tc.content)
			}
			if (chat["tools"] != nil) != tc.wantTools || (chat["functions"] != nil) != tc.wantTools {
				t.Errorf("tools=%v functions=%v, wantTools=%v", chat["tools"] != nil, chat["functions"] != nil, tc.wantTools)
			}
		})
	}
}

func TestSessionIDsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	useTestAuthDir(t, dir)
	get := func(dir, site string) string {
		setAuthDir(dir)
		h := http.Header{}
		attend(h, nil, "same session", credential{UID: "user", Site: site})
		return h.Get("X-Conversation-ID")
	}
	a := get(dir, siteWorkBuddy)
	other := get(t.TempDir(), siteWorkBuddy)
	again := get(dir, siteWorkBuddy)
	if a == "" || a != again || a == other || a == get(dir, siteWorkBuddyAI) {
		t.Error("conversation IDs must be stable and isolated by install and site")
	}
}

func TestConversationKeyCachesPerAuthDir(t *testing.T) {
	resetConversationKeyCache()
	var loads atomic.Int32
	oldLoader := loadConvKey
	loadConvKey = func(authDir string) ([]byte, error) {
		loads.Add(1)
		return oldLoader(authDir)
	}
	t.Cleanup(func() {
		loadConvKey = oldLoader
		resetConversationKeyCache()
	})

	dirA := t.TempDir()
	dirB := t.TempDir()
	useTestAuthDir(t, dirA)

	first := conversationKey()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := conversationKey(); !bytes.Equal(got, first) {
				t.Errorf("concurrent conversationKey mismatch")
			}
		}()
	}
	wg.Wait()
	if got := loads.Load(); got != 1 {
		t.Fatalf("loads for same authDir = %d, want 1", got)
	}

	setAuthDir(dirB)
	second := conversationKey()
	if bytes.Equal(first, second) {
		t.Fatal("different auth directories shared a conversation key")
	}
	_ = conversationKey()
	if got := loads.Load(); got != 2 {
		t.Fatalf("loads after switching to second authDir = %d, want 2", got)
	}

	setAuthDir(dirA)
	again := conversationKey()
	if !bytes.Equal(first, again) {
		t.Fatal("switching back to original authDir did not restore its conversation key")
	}
	if got := loads.Load(); got != 3 {
		t.Fatalf("loads after switching back = %d, want 3", got)
	}
}

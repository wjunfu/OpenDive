package model

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/mainplane-ai/mainplane/pkg/catalog"
)

// TestHelperAgyACP acts as a mock `agy acp` subprocess when invoked with OPENDIVE_MOCK_AGY=1.
func TestHelperAgyACP(t *testing.T) {
	if os.Getenv("OPENDIVE_MOCK_AGY") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	write := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Println(string(b))
	}
	for sc.Scan() {
		var pkt map[string]any
		if err := json.Unmarshal(sc.Bytes(), &pkt); err != nil {
			continue
		}
		method, _ := pkt["method"].(string)
		id := pkt["id"]
		switch method {
		case "initialize":
			write(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"agentCapabilities": map[string]any{
						"promptCapabilities": map[string]any{"image": true},
					},
				},
			})
		case "session/new":
			write(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"sessionId": "sess-1",
					"modes":     map[string]any{"currentModeId": "default"},
				},
			})
		case "session/set_model":
			write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
		case "session/prompt":
			write(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": "sess-1",
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "move 120,240\nclick "},
					},
				},
			})
			write(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": "sess-1",
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "120,240\n"},
					},
				},
			})
			write(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"stopReason": "end_turn"},
			})
		}
	}
	os.Exit(0)
}

func TestParseAgyModel(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"agy", "default", true},
		{"agy/default", "default", true},
		{"agy/gemini-3-flash", "gemini-3-flash", true},
		{"antigravity/pro", "pro", true},
		{"openai/gpt-6.1-terra", "", false},
	}
	for _, tc := range cases {
		got, ok := parseAgyModel(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("parseAgyModel(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestAgyClientStreaming(t *testing.T) {
	t.Setenv("OPENDIVE_MOCK_AGY", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	client := newAgyClient(exe, "gemini-3-flash", []string{"-test.run=TestHelperAgyACP"})
	defer client.closeLocked()

	src := Source{
		Preset: catalog.Preset{Name: "Antigravity", Provider: "agy", Model: "gemini-3-flash"},
		Name:   "Antigravity",
		login:  true,
		agy:    client,
	}
	m := New(src, nil, catalog.Cost{}, "Reply with OpenDive commands.")
	var lines []string
	reply, err := m.Send(context.Background(), []Part{
		{Text: "Click the search box"},
		{JPEG: []byte{0xff, 0xd8, 0xff, 0xd9}},
	}, func(l string) {
		lines = append(lines, l)
	})
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if reply.First.IsZero() {
		t.Fatal("expected First timestamp to be set")
	}
	want := []string{"move 120,240", "click 120,240"}
	if !slices.Equal(lines, want) {
		t.Fatalf("streamed lines = %v, want %v", lines, want)
	}
}

package aistudio

import "testing"

// TestAttachYouTubeMediaPreservesText 验证普通文本与非空白字符在附加 YouTube 媒体时不被截断为空
func TestAttachYouTubeMediaPreservesText(t *testing.T) {
	content := Content{
		Role: RoleUser,
		Parts: []Part{
			{Text: "  normal text with space  "},
			{Text: "https://www.youtube.com/watch?v=dQw4w9WgXcQ"},
		},
	}
	attached := attachYouTubeMedia(content)
	if len(attached.Parts) != 2 {
		t.Fatalf("expected 2 parts (1 text + 1 external media), got %d: %#v", len(attached.Parts), attached.Parts)
	}
	if attached.Parts[0].Text != "  normal text with space  " {
		t.Fatalf("unexpected text: %q", attached.Parts[0].Text)
	}
	if attached.Parts[1].ExternalMedia == nil {
		t.Fatalf("expected external media part")
	}
	for _, text := range []string{"  https://example.com/article  ", "  https://youtube.com/playlist?list=abc  "} {
		got := attachYouTubeMedia(Content{Role: RoleUser, Parts: []Part{{Text: text}}})
		if len(got.Parts) != 1 || got.Parts[0].Text != text {
			t.Errorf("ordinary text changed: %#v", got)
		}
	}
}

// TestAttachYouTubeMediaVideoIDs 验证文本中只有 11 位视频 ID 的链接转为视频，链接在汉字与全角标点处结束，其余链接保留为文本
func TestAttachYouTubeMediaVideoIDs(t *testing.T) {
	for _, test := range []struct{ text, media, rest string }{
		{"用一句话总结https://youtu.be/jNQXAC9IVRw这个视频", "https://www.youtube.com/watch?v=jNQXAC9IVRw", "用一句话总结这个视频"},
		{"看看 https://www.youtube.com/watch?v=jNQXAC9IVRw，讲了什么", "https://www.youtube.com/watch?v=jNQXAC9IVRw", "看看 ，讲了什么"},
		{"Embed players with `https://www.youtube.com/embed/${videoId}`.", "", "Embed players with `https://www.youtube.com/embed/${videoId}`."},
		{"Template: https://www.youtube.com/watch?v=VIDEO_ID", "", "Template: https://www.youtube.com/watch?v=VIDEO_ID"},
		{"See https://youtu.be/abc", "", "See https://youtu.be/abc"},
	} {
		got := attachYouTubeMedia(Content{Role: RoleUser, Parts: []Part{{Text: test.text}}})
		var media, rest string
		for _, part := range got.Parts {
			if part.ExternalMedia != nil {
				media = part.ExternalMedia.URL
			}
			rest += part.Text
		}
		if media != test.media || rest != test.rest {
			t.Errorf("%q: media=%q text=%q", test.text, media, rest)
		}
	}
}

// TestWithCallIDsHandlesDivergentCounts verifies withCallIDs never panics when stored tool calls exceed echoed IDs.
func TestWithCallIDsHandlesDivergentCounts(t *testing.T) {
	parts := []Part{
		{FunctionCall: &FunctionCall{ID: "orig-1", Name: "fn_a"}},
		{FunctionCall: &FunctionCall{ID: "orig-2", Name: "fn_b"}},
	}
	echoed := []Content{{Role: RoleAssistant, Parts: []Part{{FunctionCall: &FunctionCall{ID: "echo-1", Name: "fn_a"}}}}}
	got := withCallIDs(parts, echoed)
	if got[0].FunctionCall.ID != "echo-1" {
		t.Fatalf("expected first call ID echo-1, got %q", got[0].FunctionCall.ID)
	}
	if got[1].FunctionCall.ID != "orig-2" {
		t.Fatalf("expected second call ID preserved as orig-2, got %q", got[1].FunctionCall.ID)
	}
	if emptyGot := withCallIDs(parts, nil); emptyGot[0].FunctionCall.ID != "orig-1" || emptyGot[1].FunctionCall.ID != "orig-2" {
		t.Fatalf("expected original IDs preserved when echoed has none, got %q %q", emptyGot[0].FunctionCall.ID, emptyGot[1].FunctionCall.ID)
	}
}

// TestContextOverflowMatchesExpandedMessages verifies RPCError.ContextOverflow covers 400/413 overflow messages.
func TestContextOverflowMatchesExpandedMessages(t *testing.T) {
	cases := []struct {
		status int
		msg    string
		want   bool
	}{
		{400, "The input token count exceeds the maximum number of tokens allowed 1048576.", true},
		{400, "Prompt is too long: 300000 > 262144", true},
		{400, "context length exceeded for model", true},
		{413, "Request payload size exceeds the limit: 20971520 bytes.", true},
		{400, "Invalid argument: temperature out of range", false},
		{429, "input token count exceeds the maximum number of tokens allowed", false},
	}
	for _, tc := range cases {
		err := &RPCError{StatusCode: tc.status, Message: tc.msg}
		if got := err.ContextOverflow(); got != tc.want {
			t.Errorf("ContextOverflow(%d, %q) = %v, want %v", tc.status, tc.msg, got, tc.want)
		}
	}
}

// TestLinkedContentsDeduplicatesRepeatedCallIDs verifies repeated tool call IDs are rewritten uniquely and stay paired.
func TestLinkedContentsDeduplicatesRepeatedCallIDs(t *testing.T) {
	contents := []Content{
		{Role: RoleAssistant, Parts: []Part{
			{FunctionCall: &FunctionCall{ID: "dup-1", Name: "fn_a", Arguments: []byte(`{}`)}},
			{FunctionCall: &FunctionCall{ID: "dup-1", Name: "fn_b", Arguments: []byte(`{}`)}},
		}},
		{Role: RoleTool, Parts: []Part{
			{FunctionResult: &FunctionResult{ID: "dup-1", Name: "fn_a", Content: []byte(`{"ok":1}`)}},
			{FunctionResult: &FunctionResult{ID: "dup-1", Name: "fn_b", Content: []byte(`{"ok":2}`)}},
		}},
	}
	linked, err := linkedContents(contents)
	if err != nil {
		t.Fatalf("linkedContents: %v", err)
	}
	call1 := linked[0].Parts[0].FunctionCall.ID
	call2 := linked[0].Parts[1].FunctionCall.ID
	res1 := linked[1].Parts[0].FunctionResult.ID
	res2 := linked[1].Parts[1].FunctionResult.ID
	if call1 == call2 {
		t.Fatalf("expected unique call IDs, both were %q", call1)
	}
	if res1 != call1 || res2 != call2 {
		t.Fatalf("expected results paired (%q,%q), got (%q,%q)", call1, call2, res1, res2)
	}
}

// TestEncodeFunctionDeclarationHandlesDegenerateTypeSchemas verifies empty/null/non-string type schemas encode without 400 errors.
func TestEncodeFunctionDeclarationHandlesDegenerateTypeSchemas(t *testing.T) {
	decl := FunctionDeclaration{
		Name:        "compact_test_tool",
		Description: "test schema sanitization",
		Parameters: []byte(`{
			"type": "object",
			"properties": {
				"empty_arr": {"type": []},
				"null_only_arr": {"type": ["null"]},
				"null_str": {"type": "null"},
				"empty_str": {"type": ""},
				"union_variant": {"anyOf": [{"type": ["null"]}, {"type": ["string", "null"]}]},
				"numeric_type": {"type": 123}
			},
			"required": ["empty_arr"]
		}`),
	}
	wire, err := encodeFunctionDeclaration(decl)
	if err != nil {
		t.Fatalf("encodeFunctionDeclaration failed on degenerate schema.type: %v", err)
	}
	if len(wire) < 3 {
		t.Fatalf("expected encoded declaration wire length >= 3, got %d", len(wire))
	}
}

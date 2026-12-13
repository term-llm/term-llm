package responses

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
)

func fixtureVideoRequest() (ResponsesRequest, string) {
	upload := "upl_" + strings.Repeat("A", 43)
	part := Part{Type: PartFile, FileData: &core.ToolFileData{MediaType: "video/webm", UploadID: upload}}
	req := ResponsesRequest{AudioInput: true, Messages: []Message{{Role: RoleUser, Parts: []Part{part}}}}
	req.EnableClientVideo([]ToolSpec{{ClientVideo: true, Name: videoReader}})
	return req, videoID(upload)
}

func TestVideoCallsAreBoundOnlyToDeclaredAttachments(t *testing.T) {
	req, id := fixtureVideoRequest()
	valid := fmt.Sprintf(`{"type":"video_metadata_call","call_id":"meta","execution":"client","video_id":%q}`, id)
	for _, tc := range []struct {
		name string
		req  ResponsesRequest
		raw  string
	}{
		{"no declaration", ResponsesRequest{}, valid},
		{"metadata lacks execution", req, strings.Replace(valid, `"execution":"client",`, "", 1)},
		{"file path", req, strings.Replace(valid, id, "/tmp/not-attached", 1)},
		{"server", req, strings.Replace(valid, "client", "server", 1)},
		{"no correlation", req, strings.Replace(valid, `"meta"`, `""`, 1)},
		{"incomplete", req, strings.TrimSuffix(valid, "}") + `,"status":"incomplete"}`},
		{"hosted file", req, strings.TrimSuffix(valid, "}") + `,"file_id":"file-a"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newResponsesStreamEventHandler(&ResponsesClient{}, 0, false, "test", false, "", false)
			h.ordered = tc.req.orderedOutput()
			if _, err := h.bindVideoCall(0, []byte(tc.raw)); err == nil || len(h.toolState.Calls()) != 0 {
				t.Fatal("dispatched an invalid call")
			}
		})
	}
}

func TestVideoParallelOrderAndReplay(t *testing.T) {
	req, id := fixtureVideoRequest()
	h := newResponsesStreamEventHandler(&ResponsesClient{}, 0, false, "test", false, "", false)
	h.ordered = req.orderedOutput()
	events := make(chan Event, 10)
	send := stream.NewSender(t.Context(), events)
	call := func(n int) string {
		return fmt.Sprintf(`{"type":"video_read_call","id":"v%d","call_id":"read%d","execution":"client","status":"completed","video_id":%q,"compression":0.05,"start_seconds":0,"end_seconds":1,"modalities":["audio"]}`, n, n, id)
	}
	for _, i := range []int{1, 0} {
		_, err := h.HandleJSONEvent([]byte(fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i, call(i))), "", send)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.HandleJSONEvent([]byte(`{"type":"response.completed","response":{"output":[`+call(0)+`,`+call(1)+`]}}`), "", send); err != nil {
		t.Fatal(err)
	}
	if err := h.Finish(send); err != nil {
		t.Fatal(err)
	}
	assistant := Message{Role: RoleAssistant}
	var results []Message
	for i := range 2 {
		ev := <-events
		if ev.Type != EventToolCall || ev.Tool.ID != fmt.Sprint("read", i) || ev.Tool.VideoUploadID == "" {
			t.Fatalf("missing ordered call %d", i)
		}
		b, _ := json.Marshal(ev.Tool)
		if bytes.Contains(b, []byte("upl_")) {
			t.Fatal("serialized a local execution grant")
		}
		assistant.Parts = append(assistant.Parts, Part{Type: PartToolCall, ToolCall: ev.Tool})
		results = append(results, core.ToolErrorMessage(ev.Tool.ID, videoReader, "ffmpeg: /private/decoder/path", nil))
	}
	for i := range 2 {
		ev := <-events
		if ev.Type != EventProviderReplay || string(ev.ProviderReplay.Raw) != call(i) {
			t.Fatal("did not preserve ordered raw replay")
		}
		assistant.Parts = append(assistant.Parts, Part{Type: PartProviderReplay, ProviderReplay: ev.ProviderReplay})
	}
	req.Messages = append(append(req.Messages, assistant), results...)
	next := ResponsesRequest{Messages: req.Messages, ToolChoice: "none", AudioInput: true}
	next.EnableClientVideo([]ToolSpec{{ClientVideo: true, Name: videoReader}})
	full, suffix := responsesRequestInputBuilders(next)
	wire, _ := json.Marshal(full())
	if len(suffix()) != 2 || bytes.Count(wire, []byte(`"video_read_call_output"`)) != 2 || bytes.Count(wire, []byte(`"compression":0.05`)) != 2 || bytes.Contains(wire, []byte("private")) {
		t.Fatalf("bad replay: %.900s", wire)
	}
	for _, start := range []int{0, 1} {
		fallback := ResponsesRequest{Messages: req.Messages[start:]}
		fallback.stripUnsupportedVideo()
		if !fallback.omittedVideo {
			t.Error("failed to invalidate continuation")
		}
		got, _ := json.Marshal(BuildResponsesInput(fallback.Messages))
		if bytes.Contains(got, []byte("video_read_call")) || bytes.Contains(got, []byte("decoder/path")) {
			t.Errorf("orphan replay: %s", got)
		}
	}
	if len(req.Messages[1].Parts) != 4 {
		t.Fatal("rewrote original transcript")
	}
}

func TestVideoAggregateInlineMediaAndRedaction(t *testing.T) {
	msg := Message{Role: RoleTool, Parts: []Part{{Type: PartToolResult, ToolResult: &core.ToolResult{ContentParts: []core.ToolContentPart{
		{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{MediaType: "image/jpeg", Base64: "abcd"}},
		{Type: core.ToolContentPartAudioData, AudioData: &core.ToolAudioData{MediaType: "audio/wav", Base64: "efgh"}},
	}}}}}
	data := "data:image/jpeg;base64,abcd data:audio/wav;base64,efgh"
	size := int64(len(data) - 1)
	if videoMediaFits([]Message{msg, msg}, 2*size) || !videoMediaFits([]Message{msg, msg}, 2*size+1) {
		t.Error("inline budget missed replay or data URL prefixes")
	}
	if b := redactResponsesAudioBytes([]byte(data)); bytes.Contains(b, []byte("abcd")) || bytes.Contains(b, []byte("efgh")) {
		t.Errorf("leaked data URLs: %q", b)
	}
}

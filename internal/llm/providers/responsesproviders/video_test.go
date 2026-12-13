package responsesproviders

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/openaiapi"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/tools/localmedia"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

type videoApproval struct {
	path  string
	reads atomic.Int32
}

func (a *videoApproval) ApproveFile(_ context.Context, path string) (string, os.FileInfo, error) {
	if path != a.path {
		return "", nil, fmt.Errorf("not approved: %q", path)
	}
	a.reads.Add(1)
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(resolved)
	return resolved, info, err
}

func (*videoApproval) ApprovalError(error) core.ToolOutput { return core.ToolOutput{IsError: true} }

func testVideoAttachment(t *testing.T) core.Part {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dir)
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		info, err := exec.CommandContext(t.Context(), tool, "-hide_banner", "-h", "protocol=fd").CombinedOutput()
		if err != nil || !bytes.Contains(info, []byte("fd AVOptions")) {
			t.Skipf("%s needs fd: support", tool)
		}
	}
	path := filepath.Join(dir, "movie.mp4")
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-nostdin", "-cpucount", "1", "-f", "lavfi", "-i", "color=blue:s=96x64:r=20:d=2,drawbox=c=red:t=fill:enable='gte(t,1)'", "-f", "lavfi", "-i", "sine=f=880:d=2", "-c:v", "mpeg4", "-c:a", "aac", path)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("render: %v: %s", err, data)
	}
	att, err := uploadstore.ReadApprovedLocalAttachment(t.Context(), path)
	if err != nil || att.Video == nil {
		t.Fatalf("attach: %v", err)
	}
	return *att.Video
}

// The fixture intentionally knows neither the upload capability nor its path.
// It can only echo the opaque ID from the user message on this request.
type videoExchange struct {
	t         *testing.T
	video     string
	count     atomic.Int32
	stateless bool
}

func (x *videoExchange) response(body []byte) []string {
	t := x.t
	n := x.count.Add(1)
	var req struct {
		Input    []json.RawMessage `json:"input"`
		Previous string            `json:"previous_response_id"`
		Store    *bool             `json:"store"`
		Include  []string          `json:"include"`
		Tools    []struct{ Type, Execution string }
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Error(err)
		return nil
	}
	if bytes.Contains(body, []byte("upl_")) || bytes.Contains(body, []byte("movie.mp4")) || bytes.Contains(body, []byte("input_file")) {
		t.Error("leaked upload identity, path or original")
	}
	hasTool := false
	for _, tool := range req.Tools {
		if tool.Type == "video_read" && tool.Execution == "client" {
			hasTool = true
		}
	}
	if !hasTool || len(req.Input) == 0 {
		t.Errorf("missing video tool or input, step %d", n)
		return nil
	}
	if x.stateless && (req.Previous != "" || req.Store == nil || *req.Store || !slices.Contains(req.Include, "reasoning.encrypted_content")) {
		t.Error("stateless video requires store:false, encrypted reasoning and no previous ID")
	}
	if !x.stateless && n > 1 && (req.Previous != fmt.Sprintf("resp_%d", n-1) || len(req.Input) != 1) {
		t.Errorf("step %d: previous=%s, %d inputs", n, req.Previous, len(req.Input))
	}
	var item string
	switch n {
	case 1:
		for _, raw := range req.Input {
			var m struct {
				Content []struct {
					Type, Execution string
					VideoID         string `json:"video_id"`
				}
			}
			if json.Unmarshal(raw, &m) == nil && len(m.Content) == 1 && m.Content[0].Type == "input_video_reference" && m.Content[0].Execution == "client" {
				x.video = m.Content[0].VideoID
			}
		}
		if x.video == "" {
			t.Error("missing input_video_reference")
			return nil
		}
		item = fmt.Sprintf(`{"type":"video_metadata_call","id":"vm_1","execution":"client","call_id":"meta","video_id":%q}`, x.video)
	case 2:
		last := req.Input[len(req.Input)-1]
		for _, key := range []string{`"type":"video_metadata_call_output"`, `"execution":"client"`, `"call_id":"meta"`, `"duration_seconds":2`, `"source_fps":20`, `"has_audio":true`, `"width":96`, `"height":64`} {
			if !bytes.Contains(last, []byte(key)) {
				t.Errorf("missing %s in %.300s", key, last)
			}
		}
		item = fmt.Sprintf(`{"type":"video_read_call","id":"vr_1","status":"completed","call_id":"read","video_id":%q,"start_seconds":0.5,"end_seconds":1.5,"modalities":["frames","audio"],"frames":{"fps":2,"size":{"width":48,"height":32}},"compression":0.05}`, x.video)
	case 3:
		if x.stateless && (!bytes.Contains(body, []byte(`"compression":0.05`)) || !bytes.Contains(body, []byte(`"video_metadata_call_output"`))) {
			t.Error("stateless history lost metadata or compression")
		}
		if x.stateless {
			for _, raw := range req.Input {
				if bytes.Contains(raw, []byte(`"type":"video_read_call"`)) && !bytes.Contains(raw, []byte(`"execution":"client"`)) {
					t.Error("missing normalized client execution")
				}
			}
		}
		checkVideoOutput(t, req.Input[len(req.Input)-1])
		item = `{"type":"message","role":"assistant","phase":"final_answer","id":"m","content":[{"type":"output_text","text":"blue then red"}]}`
	default:
		t.Errorf("extra call %d", n)
		return nil
	}
	events := []string{fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","status":"completed","output":[%s]}}`, n, item)}
	if n == 1 {
		return events
	} // metadata only in terminal snapshot
	return append([]string{`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`}, events...)
}

func checkVideoOutput(t *testing.T, raw []byte) {
	t.Helper()
	var o struct {
		Type, Execution, Status string
		CallID                  string `json:"call_id"`
		Output                  struct {
			Frames []struct {
				At    float64 `json:"timestamp_seconds"`
				Image string  `json:"image_url"`
			}
			Audio struct {
				At  float64 `json:"start_seconds"`
				URL string  `json:"audio_url"`
			}
		}
	}
	if json.Unmarshal(raw, &o) != nil || o.Type != "video_read_call_output" || o.Execution != "client" || o.Status != "completed" || o.CallID != "read" || len(o.Output.Frames) != 2 || o.Output.Audio.At != 0.5 || !strings.HasPrefix(o.Output.Audio.URL, "data:audio/wav;base64,UklGR") {
		t.Errorf("unexpected read result: %.180s", raw)
		return
	}
	for i, frame := range o.Output.Frames {
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(frame.Image, "data:image/jpeg;base64,"))
		im, e := jpeg.Decode(bytes.NewReader(b))
		if err != nil || e != nil || im.Bounds().Dx() != 48 || im.Bounds().Dy() != 32 || frame.At != 0.5+float64(i)*0.5 {
			t.Errorf("bad frame %d", i)
			continue
		}
		r, _, blue, _ := im.At(8, 8).RGBA()
		if (i == 0 && blue <= r) || (i == 1 && r <= blue) {
			t.Errorf("wrong color at %g: red=%d blue=%d", frame.At, r, blue)
		}
	}
}

func TestOpenAIClientVideoEngine(t *testing.T) {
	part := testVideoAttachment(t)
	for _, mode := range []string{"sse-stateful", "ws-stateless", "ws-stateful", "sse-stateless", "proxy-sse-stateless"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			ws := strings.HasPrefix(mode, "ws-")
			x := &videoExchange{t: t, stateless: strings.HasSuffix(mode, "-stateless")}
			var connections atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ws {
					connections.Add(1)
					var upgrader websocket.Upgrader
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					for {
						_, body, err := conn.ReadMessage()
						if err != nil {
							return
						}
						for _, event := range x.response(body) {
							if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
								return
							}
						}
					}
				}
				body, _ := io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				for _, event := range x.response(body) {
					fmt.Fprintf(w, "data: %s\n\n", event)
				}
			}))
			defer server.Close()
			provider := &OpenAIProvider{model: Astra63, endpoint: openaiapi.Public(), responsesClient: &ResponsesClient{BaseURL: server.URL, UseWebSocket: ws, DisableServerState: x.stateless}}
			if strings.HasPrefix(mode, "proxy-") {
				binding := proxyclient.Binding{Root: server.URL, InferenceProfile: "openai", Token: "test-client"}
				if err := proxyclient.Register([]proxyclient.Binding{binding}); err != nil {
					t.Fatal(err)
				}
				store := false
				provider = NewOpenAIProviderWithOptions(binding.Token, Astra63, OpenAIProviderOptions{Endpoint: openaiapi.Endpoint{BaseURL: binding.Root}, UsePreviousResponseID: &store})
			}
			defer provider.ResetConversation()
			approval := &videoApproval{path: part.FilePath}
			reader := localmedia.NewInspectTool(approval)
			reg := engine.NewToolRegistry()
			if err := reg.Register(reader); err != nil {
				t.Fatal(err)
			}
			e := engine.NewEngine(provider, reg)
			stream, err := e.Stream(ctx, Request{MaxTurns: 4, ToolChoice: core.ToolChoice{Mode: core.ToolChoiceAuto}, Tools: reg.AllSpecs(), Messages: []Message{{Role: core.RoleUser, Parts: []Part{part, {Type: core.PartText, Text: "What changed?"}}}}})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			var text string
			for {
				ev, err := stream.Recv()
				if err == io.EOF {
					break
				}
				if err != nil || ev.Err != nil {
					t.Fatalf("stream: %v, %v", err, ev.Err)
				}
				if ev.Type == core.EventTextDelta {
					text += ev.Text
				}
				if ev.Type == core.EventDone {
					break
				}
			}
			if mode == "ws-stateful" && connections.Load() != 1 {
				t.Errorf("pinned socket not retained through reads (%d connections)", connections.Load())
			}
			if x.count.Load() != 3 || text != "blue then red" || approval.reads.Load() != 2 {
				t.Fatalf("requests=%d approvals=%d answer=%q", x.count.Load(), approval.reads.Load(), text)
			}
		})
	}
}

func TestVideoRequiresPublicAstraAndBuiltInReader(t *testing.T) {
	ref := &core.ToolFileData{MediaType: "video/mp4", UploadID: "upl_" + strings.Repeat("A", 43)}
	const proxy = "https://video-proxy.example.test"
	if err := proxyclient.Register([]proxyclient.Binding{
		{Root: proxy + "/paid", Token: "test-client", InferenceProfile: "openai"},
		{Root: proxy + "/other", Token: "test-client", InferenceProfile: "openai-compatible"},
		{Root: proxy + "/nested", Token: "test-client", InferenceProfile: "openai"},
		{Root: proxy + "/nested/responses", Token: "another-client", InferenceProfile: "openai"},
		{Root: proxy + "/different", Token: "another-client", InferenceProfile: "openai"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, model, root string
		builtin, enabled  bool
	}{
		{"supported", Astra63, openaiapi.DefaultBaseURL, true, true},
		{"other model", "gpt-6.2-sol", openaiapi.DefaultBaseURL, true, false},
		{"paid proxy", Astra63, proxy + "/paid", true, true},
		{"child path", Astra63, proxy + "/paid/sub", true, false},
		{"other profile", Astra63, proxy + "/other", true, false},
		{"shadowed operation", Astra63, proxy + "/nested", true, false},
		{"other caller", Astra63, proxy + "/different", true, false},
		{"custom endpoint", Astra63, "https://other.test/v1", true, false},
		{"untrusted tool", Astra63, openaiapi.DefaultBaseURL, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bodies []map[string]json.RawMessage
			p := &OpenAIProvider{apiKey: "test-client", model: tc.model, endpoint: openaiapi.Endpoint{BaseURL: tc.root}, responsesClient: recordedPersistentClient(t, &bodies)}
			s, err := p.Stream(t.Context(), Request{Tools: []ToolSpec{{Name: localmedia.InspectToolName, ClientVideo: tc.builtin}}, Messages: []Message{{Role: core.RoleUser, Parts: []Part{{Type: core.PartFile, FileData: ref, Text: "upload"}}}}})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if len(bodies) != 1 || bytes.Contains(bodies[0]["input"], []byte("input_video_reference")) != tc.enabled || bytes.Contains(bodies[0]["tools"], []byte(`"type":"video_read"`)) != tc.enabled {
				t.Fatalf("unexpected video admission: %s", bodies[0]["input"])
			}
		})
	}
}

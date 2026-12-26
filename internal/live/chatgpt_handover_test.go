package live

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestChatGPTHandoverWithoutProviderDelegation(t *testing.T) {
	replies := make(chan Outbound, 4)
	server := sidebandServer(t, func(conn *websocket.Conn, _ int, _ http.Header) {
		defer conn.Close()
		for _, frame := range []string{
			`{"type":"turn.done","turn":{"role":"user","transcript":"Find five interesting podcasts"}}`,
			`{"type":"turn.done","turn":{"role":"assistant","transcript":"What genre?"}}`,
			`{"type":"input_transcript.added","item":{"text":"Hand it over"}}`,
			`{"type":"turn.done","turn":{"role":"user","transcript":"Hand it over!"}}`,
		} {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
				return
			}
		}
		for {
			var reply Outbound
			if conn.ReadJSON(&reply) != nil {
				return
			}
			replies <- reply
		}
	}, nil)
	defer server.Close()
	session := &chatGPTSession{channel: dialTestSideband(t, server), handoverPhrase: "hand it over"}
	d := &fakeDelegator{run: func(_ int, emit func(DelegationChunk)) error {
		emit(DelegationChunk{Channel: ChannelSpeakable, Text: "Listen to the jazz episode."})
		return nil
	}}
	c := NewController(ControllerOptions{Session: session, Delegator: d})
	c.Start(t.Context())
	defer c.Close(context.Background())
	select {
	case got := <-replies:
		if got.Type != "session.context.append" || got.DelegationItemID != "" || got.Channel != "speakable" || len(got.Content) != 1 || got.Content[0].Text != "[BACKEND] Listen to the jazz episode." {
			t.Fatalf("reply = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no reply when the model omitted delegation.created")
	}
	if r := d.lastRequest(); r.Input != "Find five interesting podcasts" || !strings.Contains(r.TranscriptDelta, "assistant: What genre?") {
		t.Fatalf("request = %+v", r)
	}
}

func TestChatGPTHandoverBoundaries(t *testing.T) {
	user := func(text string) Event { return Event{Kind: EventTurnDone, Role: RoleUser, Text: text} }
	command := user("HAND  it over.")
	question := user("Find five episodes")
	delta := Event{Kind: EventUserTranscript, Text: "Hand it over"}
	native := Event{Kind: EventDelegationCreated, RawType: "delegation.created", DelegationID: "item_1", Text: question.Text}
	for _, tc := range []struct {
		name   string
		events []Event
		want   int
	}{
		{"no pending request", []Event{command}, 0},
		{"partial only", []Event{question, delta}, 0},
		{"mention", []Event{question, user("Don't hand it over.")}, 0},
		{"assistant", []Event{question, {Kind: EventTurnDone, Role: RoleAssistant, Text: command.Text}}, 0},
		{"unspecified role", []Event{question, {Kind: EventTurnDone, Text: command.Text}}, 0},
		{"repeat", []Event{question, command, command}, 1},
		{"native before command", []Event{question, native, command}, 1},
		{"native before final", []Event{question, delta, native, command}, 1},
		{"native before original final", []Event{native, question, command}, 1},
		{"late native amid new speech", []Event{question, command, {Kind: EventUserTranscript, Text: "Actually"}, native}, 1},
		{"provider delegates the command verbatim", []Event{question, delta, {Kind: EventDelegationCreated, RawType: "delegation.created", DelegationID: "item_cmd", Text: command.Text}, command}, 1},
		{"native after command", []Event{question, command, native}, 1},
		{"provider replay after new turn", []Event{question, command, native, user("A new question"), native}, 1},
		{"second request", []Event{question, command, user("A new question"), command}, 2},
		{"later native", []Event{question, command, user("A new question"), {Kind: EventDelegationCreated, RawType: "delegation.created", DelegationID: "item_2", Text: "A new question"}}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewController(ControllerOptions{Session: &chatGPTSession{handoverPhrase: "hand it over"}})
			for _, event := range tc.events {
				c.handleEvent(t.Context(), event)
			}
			if got := len(c.queue); got != tc.want {
				t.Fatalf("queued %d, want %d", got, tc.want)
			}
			if tc.want > 0 {
				if r := <-c.queue; r.Input != question.Text {
					t.Fatalf("first input = %q", r.Input)
				}
			}
			if tc.want == 2 {
				if r := <-c.queue; r.Input != "A new question" {
					t.Fatalf("next input = %q", r.Input)
				}
			}
		})
	}
}

func TestChatGPTHandoverSnapshot(t *testing.T) {
	router := &fakeRouter{}
	c := NewController(ControllerOptions{Session: &chatGPTSession{handoverPhrase: "hand it over"}, Router: router})
	for _, text := range []string{"Find interviews", "About jazz", "Hand it over!", "This is a separate turn"} {
		c.handleEvent(t.Context(), Event{Kind: EventTurnDone, Role: RoleUser, Text: text})
	}
	select {
	case job := <-c.routeQueue:
		c.routeDelegation(t.Context(), job)
	default:
		t.Fatal("handover bypassed the router")
	}
	if r := router.lastRequest(); r.Input != "About jazz" || !strings.Contains(r.TranscriptDelta, "Find interviews") || strings.Contains(r.TranscriptDelta, "separate turn") {
		t.Fatalf("router request = %+v", r)
	}
}

func TestChatGPTHandoverOptInAndExpiry(t *testing.T) {
	for _, phrase := range []string{"", "?!", "hand it over"} {
		c := NewController(ControllerOptions{Session: &chatGPTSession{handoverPhrase: phrase}})
		c.handleEvent(t.Context(), Event{Kind: EventTurnDone, Role: RoleUser, Text: "A stale request"})
		if c.handover != nil {
			c.handover.expires = time.Now().Add(-time.Second)
		}
		c.handleEvent(t.Context(), Event{Kind: EventTurnDone, Role: RoleUser, Text: "Hand it over"})
		if len(c.queue) != 0 {
			t.Fatalf("unexpected delegation with phrase %q", phrase)
		}
	}
}

func TestChatGPTHandoverTypedInputBreaksSequence(t *testing.T) {
	s := newFakeSession()
	c := NewController(ControllerOptions{Session: s})
	c.handover = &speechHandover{phrase: "hand it over"}
	c.handleEvent(t.Context(), Event{Kind: EventTurnDone, Role: RoleUser, Text: "Some earlier speech"})
	if err := c.AppendUserText(t.Context(), "Typed instead"); err != nil {
		t.Fatal(err)
	}
	c.handleEvent(t.Context(), Event{Kind: EventTurnDone, Role: RoleUser, Text: "Hand it over"})
	if len(c.queue) != 0 {
		t.Fatal("handed over stale speech across typed input")
	}
}

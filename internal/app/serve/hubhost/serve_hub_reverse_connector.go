package hubhost

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/term-llm/term-llm/internal/app/serve/hubnode"
	appserver "github.com/term-llm/term-llm/internal/app/serve/server"
	"github.com/term-llm/term-llm/internal/restart"
)

func LocalConnectBase(host string, port int) string {
	host = strings.TrimSpace(host)
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s", netJoinHostPortForURL(host, port))
}

func NewReverseLocalClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			// No environment proxy: reverse requests carry the node's local serve
			// token back to its own loopback listener.
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
		CheckRedirect: hubDoNotFollowRedirects,
	}
}

func netJoinHostPortForURL(host string, port int) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return fmt.Sprintf("[%s]:%d", host, port)
	}
	return fmt.Sprintf("%s:%d", host, port)
}

var hubReverseReconnectDelay = 2 * time.Second

func RunReverseConnector(ctx context.Context, hubURL, nodeID, token, localBase, allowedBasePath string, client *http.Client) {
	if client == nil {
		client = NewReverseLocalClient()
	}
	for ctx.Err() == nil {
		if err := hubReverseConnectOnce(ctx, hubURL, nodeID, token, localBase, allowedBasePath, client); err != nil && ctx.Err() == nil {
			log.Printf("hub reverse connect: %v", err)
			hubnode.LogLocalNetworkHint(log.Printf, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(hubReverseReconnectDelay):
		}
	}
}

func hubReverseConnectOnce(ctx context.Context, hubURL, nodeID, token, localBase, allowedBasePath string, client *http.Client) error {
	u, err := url.Parse(strings.TrimRight(hubURL, "/") + "/api/connect")
	if err != nil {
		return err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return fmt.Errorf("unsupported hub url scheme %q", u.Scheme)
	}
	q := u.Query()
	q.Set("node_id", nodeID)
	u.RawQuery = q.Encode()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+token)
	header.Set(hubNodeIDHeader, nodeID)
	dialer := *websocket.DefaultDialer
	dialer.Subprotocols = []string{reverseFlowProtocol}
	conn, _, err := dialer.DialContext(ctx, u.String(), header)
	if err != nil {
		return err
	}
	defer conn.Close()
	var writeMu sync.Mutex
	donePing := make(chan struct{})
	defer close(donePing)
	if err := appserver.SetReverseHeartbeat(conn, nil); err != nil {
		return err
	}
	go appserver.RunReversePingLoop(conn, &writeMu, donePing)
	log.Printf("hub reverse connect: node %q connected to %s", nodeID, hubURL)
	activeMu := sync.Mutex{}
	active := map[string]*reverseSender{}
	defer func() {
		activeMu.Lock()
		defer activeMu.Unlock()
		for _, sender := range active {
			sender.cancel()
		}
	}()
	for {
		var req hubReverseRequest
		if err := conn.ReadJSON(&req); err != nil {
			return err
		}
		if req.Type == hubReverseFrameCancel || req.Type == reverseFrameAck {
			activeMu.Lock()
			sender := active[req.ID]
			activeMu.Unlock()
			if sender == nil {
				continue // completion raced an in-flight control frame
			}
			if req.Type == hubReverseFrameCancel {
				sender.cancel()
			} else {
				sender.acknowledge(req.Consumed)
			}
			continue
		}
		reqCtx, release, reloadErr := restart.Default.Activity(ctx)
		if reloadErr != nil {
			writeMu.Lock()
			_ = conn.WriteJSON(hubReverseResponse{Type: hubReverseFrameResponseStart, ID: req.ID, Status: 503, Error: reloadErr.Error()})
			writeMu.Unlock()
			continue
		}
		reqCtx, cancel := context.WithCancel(reqCtx)
		sender := &reverseSender{cancel: cancel}
		if conn.Subprotocol() == reverseFlowProtocol {
			sender.wake = make(chan struct{}, 1)
		}
		activeMu.Lock()
		active[req.ID] = sender
		activeMu.Unlock()
		go func() {
			defer release()
			defer func() {
				activeMu.Lock()
				if active[req.ID] == sender {
					delete(active, req.ID)
				}
				activeMu.Unlock()
				cancel()
			}()
			// The credit wait must not hold writeMu: sibling responses and
			// heartbeat traffic still need the socket.
			flow := sender.wake != nil
			handleHubReverseRequest(reqCtx, req, token, localBase, allowedBasePath, client, func(resp hubReverseResponse) error {
				if resp.StartsEventStream() {
					flow = false
				}
				if flow && resp.Type == hubReverseFrameResponseBody {
					if err := sender.reserve(reqCtx); err != nil {
						return err
					}
				}
				writeMu.Lock()
				defer writeMu.Unlock()
				_ = conn.SetWriteDeadline(time.Now().Add(hubReverseWriteWait))
				err := conn.WriteJSON(resp)
				_ = conn.SetWriteDeadline(time.Time{})
				return err
			})
		}()
	}
}

func handleHubReverseRequest(ctx context.Context, frame hubReverseRequest, token, localBase, allowedBasePath string, client *http.Client, writeFrame func(hubReverseResponse) error) {
	appserver.HandleHubReverseRequest(ctx, frame, token, localBase, allowedBasePath, client, writeFrame)
}

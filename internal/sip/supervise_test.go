package sip

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSupervisorAutoReconnectAndEventDispatch(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var connCount atomic.Int32
	readyAttempt2 := make(chan struct{}, 1)
	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			n := connCount.Add(1)
			go func(c net.Conn, attempt int32) {
				defer c.Close()
				_, _ = c.Write([]byte("Content-Type: auth/request\n\n"))
				br := bufio.NewReader(c)
				for {
					line, rErr := br.ReadString('\n')
					if rErr != nil {
						return
					}
					line = strings.TrimSpace(line)
					if line == "" {
						continue
					}
					if strings.HasPrefix(line, "auth ") {
						_, _ = c.Write([]byte("Content-Type: command/reply\nReply-Text: +OK accepted\n\n"))
					} else if strings.HasPrefix(line, "event ") {
						_, _ = c.Write([]byte("Content-Type: command/reply\nReply-Text: +OK event listener enabled plain\n\n"))
						if attempt == 1 {
							// Simulate abrupt FreeSWITCH restart on first connection.
							return
						}
						// Wait until Supervisor has subscribed before pushing events on attempt 2.
						<-readyAttempt2
						ev1 := "Event-Name: CHANNEL_PARK\nUnique-ID: call-sup-1\n\n"
						_, _ = c.Write([]byte(fmt.Sprintf("Content-Type: text/event-plain\nContent-Length: %d\n\n%s", len(ev1), ev1)))
						ev2 := "Event-Name: CHANNEL_HANGUP_COMPLETE\nUnique-ID: call-sup-1\nHangup-Cause: NORMAL_CLEARING\n\n"
						_, _ = c.Write([]byte(fmt.Sprintf("Content-Type: text/event-plain\nContent-Length: %d\n\n%s", len(ev2), ev2)))
					}
				}
			}(conn, n)
		}
	}()

	gotEvents := make(chan string, 4)
	sup := NewSupervisor(SupervisorConfig{
		Addr:        ln.Addr().String(),
		Password:    "ClueCon",
		BaseBackoff: 20 * time.Millisecond,
		MaxBackoff:  100 * time.Millisecond,
		OnStateChange: func(connected bool, _ error) {
			if connected && connCount.Load() >= 2 {
				select {
				case readyAttempt2 <- struct{}{}:
				default:
				}
			}
		},
		OnEvent: func(_ context.Context, ev *Event) {
			gotEvents <- ev.Name() + ":" + ev.UUID()
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = sup.Run(ctx) }()

	seen := map[string]bool{}
	deadline := time.After(3 * time.Second)
	for len(seen) < 2 {
		select {
		case e := <-gotEvents:
			seen[e] = true
		case <-deadline:
			t.Fatalf("timed out waiting for reconnect events; seen=%v conns=%d", seen, connCount.Load())
		}
	}
	if !seen["CHANNEL_PARK:call-sup-1"] || !seen["CHANNEL_HANGUP_COMPLETE:call-sup-1"] {
		t.Fatalf("unexpected events: %v", seen)
	}
	if connCount.Load() < 2 {
		t.Fatalf("expected reconnect (conns >= 2), got %d", connCount.Load())
	}
}

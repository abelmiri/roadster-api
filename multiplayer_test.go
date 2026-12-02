package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func gameRead(t *testing.T, c *websocket.Conn, kind string) map[string]any {
	t.Helper()
	for {
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		var message map[string]any
		if err := c.ReadJSON(&message); err != nil {
			t.Fatalf("read %s: %v", kind, err)
		}
		if message["type"] == kind {
			return message
		}
	}
}

func gameSend(t *testing.T, c *websocket.Conn, message any) {
	t.Helper()
	if err := c.WriteJSON(message); err != nil {
		t.Fatal(err)
	}
}

func TestGameSocketAllowsSixPlayersAndBroadcastsRace(t *testing.T) {
	a := &app{origin: "https://roadster-game-ten.vercel.app", hub: newGameHub()}
	server := httptest.NewServer(a.routes())
	defer server.Close()
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/game/socket"
	header := http.Header{"Origin": []string{a.origin}}
	clients := make([]*websocket.Conn, 6)
	ids := make([]int, len(clients))
	for i := range clients {
		conn, _, err := websocket.DefaultDialer.Dial(url, header)
		if err != nil {
			t.Fatal(err)
		}
		clients[i] = conn
		defer conn.Close()
		ids[i] = int(gameRead(t, conn, "hello")["id"].(float64))
		gameSend(t, conn, map[string]any{"type": "identify", "name": fmt.Sprintf("Player %d", i)})
	}
	if players := gameRead(t, clients[0], "presence")["players"].([]any); len(players) == 0 {
		t.Fatal("online presence was empty")
	}
	var room string
	for i := 1; i < len(clients); i++ {
		gameSend(t, clients[0], map[string]any{"type": "invite", "target": ids[i]})
		invitation := gameRead(t, clients[i], "invitation")
		room = invitation["room"].(string)
		gameSend(t, clients[i], map[string]any{"type": "accept", "room": room})
		for {
			players := gameRead(t, clients[0], "room")["players"].([]any)
			if len(players) == i+1 {
				break
			}
			if len(players) > i+1 {
				t.Fatalf("after accept %d, room has %d players", i, len(players))
			}
		}
	}
	gameSend(t, clients[0], map[string]any{"type": "start"})
	started := gameRead(t, clients[0], "room")
	if started["phase"] != "countdown" || len(started["players"].([]any)) != 6 {
		t.Fatalf("unexpected start: %+v", started)
	}
	a.hub.tick(time.Now().Add(4 * time.Second))
	if racing := gameRead(t, clients[0], "room"); racing["phase"] != "racing" {
		t.Fatalf("expected racing: %+v", racing)
	}
	pose := map[string]float64{"x": 1000, "y": 0, "angle": 0}
	gameSend(t, clients[5], map[string]any{"type": "drive", "round": 1, "car": pose,
		"wheels": []any{pose, pose}, "distance": 1000, "crashed": false})
	if drive := gameRead(t, clients[0], "drive"); int(drive["id"].(float64)) != ids[5] {
		t.Fatalf("wrong driver's state: %+v", drive)
	}
	if room := gameRead(t, clients[0], "room"); room["phase"] != "racing" || int(room["winner"].(float64)) != ids[5] {
		t.Fatalf("the winner should be recorded while rivals are still racing: %+v", room)
	}
	gameRead(t, clients[5], "drive")
	for i := 0; i < 5; i++ {
		distance := 1000 - 100*i
		gameSend(t, clients[i], map[string]any{"type": "drive", "round": 1, "car": pose,
			"wheels": []any{pose, pose}, "distance": distance, "crashed": i != 0})
		if drive := gameRead(t, clients[5], "drive"); int(drive["id"].(float64)) != ids[i] {
			t.Fatalf("winner should keep receiving rival drives: %+v", drive)
		}
	}
	result := gameRead(t, clients[0], "room")
	if result["phase"] != "results" || int(result["winner"].(float64)) != ids[5] {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestRaceModesAndPublicLobby(t *testing.T) {
	for _, goal := range []int{1000, 2000, 5000, 0} {
		t.Run(fmt.Sprint(goal), func(t *testing.T) {
			h := &gameHub{clients: map[int]*gameClient{}, rooms: map[string]*gameRoom{}, invites: map[int]gameInvite{}}
			now := time.Now()
			for id := 1; id <= 8; id++ {
				h.clients[id] = &gameClient{id: id, name: fmt.Sprint(id), out: make(chan []byte, 128)}
			}
			host := h.clients[1]
			h.invite(host, 2, now)
			for id := 2; id <= 8; id++ {
				h.handle(h.clients[id], gameInput{Type: "join", Room: host.room.code}, now)
			}
			if len(host.room.players) != 8 {
				t.Fatal("all eight players must join one lobby")
			}
			h.handle(host, gameInput{Type: "configure", DistanceGoal: goal}, now)
			h.handle(h.clients[2], gameInput{Type: "configure", DistanceGoal: 123}, now)
			if host.room.target != float64(goal) {
				t.Fatal("only host can choose a supported mode")
			}
			h.start(host, now)
			if (goal == 0) != host.room.endsAt.IsZero() {
				t.Fatal("endless must have no deadline")
			}
			h.tick(now.Add(4 * time.Second))
			pose := gamePose{X: 1500}
			h.drive(host, gameInput{Round: 1, Car: &pose, Wheels: []gamePose{pose, pose}, Distance: 1500}, now.Add(5*time.Second))
			if host.room.phase != "racing" || (host.room.winner != nil) != (goal == 1000) {
				t.Fatal("only 1000m should have a winner, and the room should still be racing")
			}
			if goal == 0 {
				h.tick(now.Add(24 * time.Hour))
				if host.room.phase != "racing" {
					t.Fatal("endless timed out")
				}
			}
			h.presence()
			var last map[string]any
			for len(h.clients[8].out) > 0 {
				if err := json.Unmarshal(<-h.clients[8].out, &last); err != nil {
					t.Fatal(err)
				}
			}
			if last["type"] != "presence" || len(last["players"].([]any)) != 8 {
				t.Fatal("presence must include racing players")
			}
			if goal == 1000 {
				r := host.room
				finalDrive := r.winner.Drive
				h.drive(host, gameInput{Round: 1, Car: &pose, Wheels: []gamePose{pose, pose}, Distance: 1500, Crashed: true}, now.Add(6*time.Second))
				if r.winner.Drive != finalDrive {
					t.Fatal("a finished driver's pose and outcome must be final")
				}
				h.leave(host, now.Add(7*time.Second))
				for id := 2; id < 8; id++ {
					h.leave(h.clients[id], now.Add(8*time.Second))
				}
				if r.phase != "racing" || r.winner.ID != host.id || r.winner.Connected {
					t.Fatal("the last active driver should keep racing after the winner leaves")
				}
				h.tick(r.endsAt)
				if r.phase != "results" || r.winner.ID != host.id {
					t.Fatal("the deadline must preserve the first finisher")
				}
			}
		})
	}
}

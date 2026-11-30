package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestFlowBillingAndNoDeadlock(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	srv, err := NewServer(Config{
		Addr:               ":0",
		DatabasePath:       dbPath,
		JWTSecret:          "test-jwt-secret-0123456789abcdef",
		AdminUsername:      "admin",
		AdminPassword:      "StrongAdminPass!123",
		TokenTTL:           time.Hour,
		WSTicketTTL:        time.Minute,
		NodeCommandTimeout: time.Second,
		LoginRateLimit:     60,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	t.Cleanup(func() { _ = srv.db.Close() })

	now := time.Now().UnixMilli()
	resUser, err := srv.db.Exec(`INSERT INTO user (user, pwd, role_id, exp_time, flow, in_flow, out_flow, flow_reset_time, num, subscription_token, created_time, updated_time, status) VALUES ('alice', 'x', 1, 0, 100, 0, 0, 1, 10, 'tok', ?, ?, 1)`, now, now)
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}
	userID, _ := resUser.LastInsertId()

	resInNode, err := srv.db.Exec(`INSERT INTO node (name, secret, ip, server_ip, port_sta, port_end, version, http, tls, socks, created_time, updated_time, status) VALUES ('in-node', 'in-secret-123456', '1.1.1.1', '1.1.1.1', 10000, 20000, 'v1', 0, 1, 0, ?, ?, 1)`, now, now)
	if err != nil {
		t.Fatalf("insert in-node: %v", err)
	}
	inNodeID, _ := resInNode.LastInsertId()

	resOutNode, err := srv.db.Exec(`INSERT INTO node (name, secret, ip, server_ip, port_sta, port_end, version, http, tls, socks, created_time, updated_time, status) VALUES ('out-node', 'out-secret-123456', '2.2.2.2', '2.2.2.2', 10000, 20000, 'v1', 0, 1, 0, ?, ?, 1)`, now, now)
	if err != nil {
		t.Fatalf("insert out-node: %v", err)
	}
	outNodeID, _ := resOutNode.LastInsertId()

	resTun, err := srv.db.Exec(`INSERT INTO tunnel (name, traffic_ratio, in_node_id, in_ip, out_node_id, out_ip, type, protocol, flow, tcp_listen_addr, udp_listen_addr, interface_name, created_time, updated_time, status) VALUES ('relay-tun', 1.5, ?, '1.1.1.1', ?, '2.2.2.2', 2, 'tls', 1, '[::]', '[::]', '', ?, ?, 1)`, inNodeID, outNodeID, now, now)
	if err != nil {
		t.Fatalf("insert tunnel: %v", err)
	}
	tunnelID, _ := resTun.LastInsertId()

	resUT, err := srv.db.Exec(`INSERT INTO user_tunnel (user_id, tunnel_id, speed_id, num, flow, in_flow, out_flow, flow_reset_time, exp_time, status) VALUES (?, ?, NULL, 10, 100, 0, 0, 1, 0, 1)`, userID, tunnelID)
	if err != nil {
		t.Fatalf("insert user_tunnel: %v", err)
	}
	userTunnelID, _ := resUT.LastInsertId()

	resFwd, err := srv.db.Exec(`INSERT INTO forward (user_id, user_name, name, tunnel_id, in_port, out_port, remote_addr, strategy, interface_name, in_flow, out_flow, created_time, updated_time, status, inx) VALUES (?, 'alice', 'f1', ?, 10001, 10002, '8.8.8.8:53', 'fifo', '', 0, 0, ?, ?, 1, 0)`, userID, tunnelID, now, now)
	if err != nil {
		t.Fatalf("insert forward: %v", err)
	}
	forwardID, _ := resFwd.LastInsertId()

	baseSvc := buildServiceName(forwardID, userID, userTunnelID)

	sendFlow := func(secret string, payload interface{}) string {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/flow/upload", bytes.NewReader(raw))
		req.Header.Set("X-Node-Secret", secret)
		rec := httptest.NewRecorder()
		srv.handleFlowUpload(rec, req)
		return rec.Body.String()
	}

	// 1. 4-segment _tcp report on InNode should bill (1000 * 1.5 = 1500 U, 2000 * 1.5 = 3000 D)
	if resp := sendFlow("in-secret-123456", FlowDTO{N: baseSvc + "_tcp", U: 1000, D: 2000}); resp != "ok" {
		t.Fatalf("expected ok, got %q", resp)
	}
	// 2. 4-segment _udp report on InNode should also bill (+600 U, +1200 D -> total U=2100, D=4200)
	if resp := sendFlow("in-secret-123456", FlowDTO{N: baseSvc + "_udp", U: 400, D: 800}); resp != "ok" {
		t.Fatalf("expected ok, got %q", resp)
	}
	// 3. 4-segment _tls relay exit report on OutNode must return "ok" WITHOUT double-billing
	if resp := sendFlow("out-secret-123456", FlowDTO{N: baseSvc + "_tls", U: 1000, D: 2000}); resp != "ok" {
		t.Fatalf("expected ok, got %q", resp)
	}
	// 4. Negative flow injection and forged encrypted envelope must be ignored
	_ = sendFlow("in-secret-123456", FlowDTO{N: baseSvc + "_tcp", U: -999999, D: -999999})
	_ = sendFlow("in-secret-123456", map[string]interface{}{
		"encrypted": true,
		"data":      "invalid-ciphertext",
		"n":         baseSvc + "_tcp",
		"u":         999999,
		"d":         999999,
	})

	u, err := srv.getUserByID(userID)
	if err != nil {
		t.Fatalf("getUserByID: %v", err)
	}
	if u.OutFlow != 2100 || u.InFlow != 4200 {
		t.Fatalf("unexpected billed user flow: got out=%d in=%d, want out=2100 in=4200", u.OutFlow, u.InFlow)
	}

	// 5. Verify previously deadlocking query paths complete cleanly
	done := make(chan error, 1)
	go func() {
		if _, err := srv.listAccessibleTunnels(userID, 1); err != nil {
			done <- err
			return
		}
		if err := srv.captureHourlyStatistics(); err != nil {
			done <- err
			return
		}
		srv.resetFlowAndExpireAccounts()
		done <- nil
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("former deadlock path failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock detected in SQLite query path")
	}

	// 6. Verify SSRF / private IP guard for non-admin vs admin
	if msg := validateForwardRemoteAddr("127.0.0.1:6365", false); msg == "" {
		t.Fatal("expected non-admin loopback target to be rejected")
	}
	if msg := validateForwardRemoteAddr("169.254.169.254:80", false); msg == "" {
		t.Fatal("expected non-admin metadata target to be rejected")
	}
	if msg := validateForwardRemoteAddr("127.0.0.1:8080", true); msg != "" {
		t.Fatalf("expected admin target to be allowed, got: %s", msg)
	}
	if msg := validateForwardRemoteAddr("8.8.8.8:53", false); msg != "" {
		t.Fatalf("expected public target to be allowed, got: %s", msg)
	}
}

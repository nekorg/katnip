package katnip

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func startMockKittySock(t *testing.T, reply func(cmd kittySockMsg) map[string]any) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "katnip-rc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "kitty.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 4096)
		n, err := conn.Read(buf)
		if err != nil {
			return
		}
		frame := bytes.TrimPrefix(buf[:n], kittyMsgPrefix)
		frame = bytes.TrimSuffix(frame, kittyMsgSuffix)
		var req kittySockMsg
		_ = json.Unmarshal(frame, &req)
		resp, _ := json.Marshal(reply(req))
		_, _ = conn.Write(packMsg(resp))
	}()
	return sock
}

func TestScreenshotBytes(t *testing.T) {
	want := []byte("\x89PNG\r\n\x1a\nfake-png")
	var gotPayload map[string]any
	sock := startMockKittySock(t, func(req kittySockMsg) map[string]any {
		if req.Command != "screenshot" {
			return map[string]any{"ok": false, "error": "unexpected cmd " + req.Command}
		}
		if req.Async == "" {
			return map[string]any{"ok": false, "error": "missing async id"}
		}
		_ = json.Unmarshal(req.Payload, &gotPayload)
		return map[string]any{"ok": true, "data": base64.StdEncoding.EncodeToString(want)}
	})

	k := NewKitty(sock)
	defer k.Close()

	got, err := k.Screenshot(ScreenshotOptions{Match: "id:42"})
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if gotPayload["match"] != "id:42" {
		t.Fatalf("payload match = %v, want id:42", gotPayload["match"])
	}
}

func TestScreenshotOutputPath(t *testing.T) {
	var gotPayload map[string]any
	sock := startMockKittySock(t, func(req kittySockMsg) map[string]any {
		_ = json.Unmarshal(req.Payload, &gotPayload)
		return map[string]any{"ok": true, "data": "Screenshot saved to: /tmp/out.png"}
	})

	k := NewKitty(sock)
	defer k.Close()

	got, err := k.Screenshot(ScreenshotOptions{OutputPath: "/tmp/out.png"})
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil bytes when OutputPath is set, got %d bytes", len(got))
	}
	if gotPayload["output_path"] != "/tmp/out.png" {
		t.Fatalf("payload output_path = %v, want /tmp/out.png", gotPayload["output_path"])
	}
}

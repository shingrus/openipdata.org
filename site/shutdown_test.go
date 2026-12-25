package main

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The real binary, a fake Redis that answers EXEC late, and a request that is still running when
// SIGTERM comes: the last flush must come after srv.Shutdown (so it holds that request) and the
// process must wait for it (so it is stored before the process ends).
func TestShutdownFlushesAfterTheLastRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	bin := filepath.Join(t.TempDir(), "site")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	m := newStatsRedis(t)
	m.mu.Lock()
	m.execDelay = 700 * time.Millisecond
	m.mu.Unlock()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "TEST_IP=185.220.101.1", "GEO_MMDB=testdata/lookup-geo.mmdb", "ASN_MMDB=testdata/lookup-asn.mmdb",
		"LISTEN="+addr, "BEACON_ZONE=r.example.test", "REDIS_ADDR="+m.addr)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { cmd.Process.Kill() }) // after a normal exit this fails harmlessly

	up := false
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if r, err := http.Get("http://" + addr + "/healthz"); err == nil {
			r.Body.Close()
			up = true
			break
		}
	}
	if !up {
		t.Fatal("the binary did not start")
	}
	// The real listener goes through noTransform (main.go).
	page, err := http.Get("http://" + addr + "/bulk-ip-lookup")
	if err != nil {
		t.Fatal(err)
	}
	page.Body.Close()
	if cc := page.Header.Get("Cache-Control"); page.StatusCode != 200 || !strings.HasSuffix(cc, ", no-transform") {
		t.Errorf("an HTML page of the binary: %d, Cache-Control %q", page.StatusCode, cc)
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup_ip","arguments":{"ips":["8.8.8.8"]}}}`
	post := func(c net.Conn, part string) {
		fmt.Fprint(c, part)
	}
	head := fmt.Sprintf("POST /mcp HTTP/1.1\r\nHost: mcp.openipdata.org\r\nUser-Agent: node\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(body))
	// One call that is finished before the signal.
	c1, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	post(c1, head+body)
	if l, _ := bufio.NewReader(c1).ReadString('\n'); !strings.Contains(l, "200") {
		t.Fatalf("first call: %q", l)
	}
	c1.Close()
	// One call whose body is half sent when SIGTERM comes.
	c2, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	half := len(body) / 2
	post(c2, head+body[:half])
	time.Sleep(200 * time.Millisecond) // the server is reading the body
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // Shutdown has begun and waits for the request
	select {
	case err := <-exited:
		t.Fatalf("the process ended before the running request was done: %v", err)
	default:
	}
	post(c2, body[half:])
	c2.SetReadDeadline(time.Now().Add(5 * time.Second))
	if l, err := bufio.NewReader(c2).ReadString('\n'); err != nil || !strings.Contains(l, "200") {
		t.Fatalf("the running request: %q %v", l, err)
	}
	select {
	case <-exited:
	case <-time.After(15 * time.Second):
		t.Fatal("the process did not end")
	}
	// The moment the process has ended, both calls are stored.
	if got := m.get(mcpStatsKey, "lookup_ip"); got != "2" {
		t.Errorf("stored %q, want 2: the last flush came before the last request, or the process did not wait for it", got)
	}
}

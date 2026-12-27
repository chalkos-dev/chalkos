package lab

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeQMP serves one connection: it sends the greeting, then answers each command
// with the next reply from replies, writing an event before every reply.
func fakeQMP(t *testing.T, replies ...string) (path string, commands chan string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "qmp.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	commands = make(chan string, len(replies))
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.Write([]byte(`{"QMP": {"version": {}, "capabilities": []}}` + "\n"))
		r := bufio.NewReader(conn)
		for _, reply := range replies {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			var req struct{ Execute string }
			json.Unmarshal([]byte(line), &req)
			commands <- req.Execute
			conn.Write([]byte(`{"event": "RESET", "data": {}}` + "\n"))
			conn.Write([]byte(reply + "\n"))
		}
	}()
	return path, commands
}

func TestQMPExecuteSkipsEvents(t *testing.T) {
	path, commands := fakeQMP(t, `{"return": {}}`, `{"return": {"status": "running"}}`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	q, err := dialQMP(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if got := <-commands; got != "qmp_capabilities" {
		t.Fatalf("first command = %q, want qmp_capabilities", got)
	}

	ret, err := q.Execute("query-status", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ret), `"running"`) {
		t.Fatalf("return = %s, want status running", ret)
	}
}

func TestQMPExecuteReturnsErrors(t *testing.T) {
	path, _ := fakeQMP(t, `{"return": {}}`, `{"error": {"class": "GenericError", "desc": "boom"}}`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	q, err := dialQMP(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if _, err := q.Execute("system_reset", nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want GenericError boom", err)
	}
}

func TestDialQMPWaitsForSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := dialQMP(ctx, path); err == nil {
		t.Fatal("dialQMP succeeded without a server")
	}
}

// CPUState keeps the main registers of each CPU.
func TestCPUState(t *testing.T) {
	registers := "\r\nCPU#0\r\nRAX=0000000050415453 RBX=0000000000087001\r\nR8 =0000000000000000 R9 =0000000000000000\r\n" +
		"RIP=000000007b00f244 RFL=00000206 [-----P-] CPL=0 II=0 A20=1 SMM=0 HLT=0\r\nES =0030 0000000000000000\r\n" +
		"CR0=80010033 CR2=0000000000000000\r\nEFER=0000000000000d00\r\nFPR0=0000000000000000 0000\r\nXMM00=0000000000000000\r\n" +
		"\r\nCPU#1\r\nEAX=00000000 EBX=00000000\r\nEIP=0000fff0 EFL=00000002 [-------] CPL=0 II=0 A20=1 SMM=0 HLT=0\r\nCR0=00000010 CR2=00000000\r\n"
	reply, err := json.Marshal(map[string]string{"return": registers})
	if err != nil {
		t.Fatal(err)
	}
	path, _ := fakeQMP(t, `{"return": {}}`, string(reply))
	q, err := dialQMP(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	vm := &VM{QMP: q}
	got, err := vm.CPUState(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	want := `CPU#0
RAX=0000000050415453 RBX=0000000000087001
R8 =0000000000000000 R9 =0000000000000000
RIP=000000007b00f244 RFL=00000206 [-----P-] CPL=0 II=0 A20=1 SMM=0 HLT=0
CR0=80010033 CR2=0000000000000000
EFER=0000000000000d00
CPU#1
EAX=00000000 EBX=00000000
EIP=0000fff0 EFL=00000002 [-------] CPL=0 II=0 A20=1 SMM=0 HLT=0
CR0=00000010 CR2=00000000`
	if got != want {
		t.Errorf("the CPUs:\n%s\nwant:\n%s", got, want)
	}
}

// CPUState gives up if QEMU does not answer in time. Every later command then fails at once, so that
// stopping the VM does not wait for an answer either.
func TestCPUStateGivesUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qmp.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.Write([]byte(`{"QMP": {"version": {}, "capabilities": []}}` + "\n" + `{"return": {}}` + "\n"))
		// Read the commands, but answer none.
		io.Copy(io.Discard, conn)
	}()
	q, err := dialQMP(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	vm := &VM{QMP: q}
	if _, err := vm.CPUState(10 * time.Millisecond); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("CPUState = %v, want a timeout", err)
	}
	if _, err := q.Execute("quit", nil); err == nil {
		t.Error("a command after the timeout succeeded")
	}
}

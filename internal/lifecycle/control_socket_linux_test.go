//go:build linux

package lifecycle

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestControlSocketCrashHelper(t *testing.T) {
	path := os.Getenv("WB2API_CONTROL_CRASH_HELPER")
	if path == "" {
		return
	}
	if _, err := ListenControl(path, http.NewServeMux()); err != nil {
		t.Fatal(err)
	}
	fmt.Println("listener-ready")
	select {}
}

func TestControlSocketRecoversAfterKilledOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.sock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestControlSocketCrashHelper$")
	cmd.Env = append(os.Environ(), "WB2API_CONTROL_CRASH_HELPER="+path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ready := make(chan bool, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		ready <- scanner.Scan() && scanner.Text() == "listener-ready"
	}()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("helper did not start")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("helper startup timed out")
	}
	if err = cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if _, err = os.Lstat(path); err != nil {
		t.Fatal("crash fixture did not leave a socket", err)
	}
	l, err := listenControlSocket(path)
	if err != nil {
		t.Fatal("stale socket prevented restart", err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err = listenControlSocket(path)
	if err != nil {
		t.Fatal("clean restart failed", err)
	}
	_ = l.Close()
}

func TestControlSocketNeverReclaimsLiveOrNonSocketPaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.sock")
	legacy, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	before, _ := os.Lstat(path)
	if l, err := listenControlSocket(path); err == nil {
		l.Close()
		t.Fatal("reclaimed live legacy listener")
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("live socket changed")
	}
	for _, kind := range []string{"file", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "control.sock")
			if kind == "file" {
				err = os.WriteFile(p, []byte("keep"), 0600)
			} else {
				err = os.Symlink(path, p)
			}
			if err != nil {
				t.Fatal(err)
			}
			if l, err := listenControlSocket(p); err == nil {
				l.Close()
				t.Fatal("reclaimed non-socket")
			}
			if _, err := os.Lstat(p); err != nil {
				t.Fatal("non-socket removed")
			}
		})
	}
}

func TestControlSocketLockOutlivesPathname(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.sock")
	l, err := listenControlSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if other, err := listenControlSocket(path); err == nil {
		other.Close()
		t.Fatal("ownership lock lost with pathname")
	}
}

func TestControlSocketDirectoryCompatibility(t *testing.T) {
	for _, mode := range []os.FileMode{0700, 0750, 0755, 0770, 0777} {
		t.Run(fmt.Sprintf("%o", mode), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			l, err := listenControlSocket(filepath.Join(dir, "control.sock"))
			if mode&0022 != 0 {
				if err == nil {
					l.Close()
					t.Fatal("accepted a directory writable by another principal")
				}
				return
			}
			if err != nil {
				t.Fatal("safe legacy directory rejected", err)
			}
			_ = l.Close()
		})
	}
}

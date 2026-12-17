//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

type healthProcFixture struct{ root, dir, cwd, exe string }

func newHealthProcFixture(t *testing.T, args []string, environment, config string) healthProcFixture {
	t.Helper()
	base := t.TempDir()
	f := healthProcFixture{root: filepath.Join(base, "proc"), cwd: filepath.Join(base, "wrapper-cwd"), exe: filepath.Join(base, "wb2api")}
	f.dir = filepath.Join(f.root, "222")
	for _, directory := range []string{filepath.Join(f.root, "self"), filepath.Join(f.dir, "fd"), filepath.Join(f.dir, "net"), f.cwd} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeHealthFixture(t, f.exe, "synthetic executable identity")
	for _, path := range []string{filepath.Join(f.root, "self", "exe"), filepath.Join(f.dir, "exe")} {
		if err := os.Symlink(f.exe, path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(f.cwd, filepath.Join(f.dir, "cwd")); err != nil {
		t.Fatal(err)
	}
	writeHealthFixture(t, filepath.Join(f.dir, "cmdline"), strings.Join(append([]string{f.exe}, args...), "\x00")+"\x00")
	writeHealthFixture(t, filepath.Join(f.dir, "environ"), environment)
	writeHealthFixture(t, filepath.Join(f.cwd, "config.json"), config)
	f.setStart(t, "1234")
	return f
}

func writeHealthFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func (f healthProcFixture) setStart(t *testing.T, start string) {
	fields := strings.Fields("S 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0")
	fields[19] = start
	writeHealthFixture(t, filepath.Join(f.dir, "stat"), "222 (wb2api (fixture)) "+strings.Join(fields, " "))
}

func procIPHex(ip net.IP) string {
	if v4 := ip.To4(); v4 != nil {
		return fmt.Sprintf("%08X", binary.NativeEndian.Uint32(v4))
	}
	ip = ip.To16()
	var out strings.Builder
	for i := 0; i < 16; i += 4 {
		fmt.Fprintf(&out, "%08X", binary.NativeEndian.Uint32(ip[i:i+4]))
	}
	return out.String()
}

func procTCPRow(host string, port uint64, inode string) string {
	return fmt.Sprintf("0: %s:%04X 00000000:0000 0A 00000000:00000000 00:00000000 00000000 10001 0 %s 1\n", procIPHex(net.ParseIP(host)), port, inode)
}

func (f healthProcFixture) listener(t *testing.T, address, inode string, own bool) {
	t.Helper()
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	tcp, tcp6 := "", ""
	if net.ParseIP(host).To4() != nil {
		tcp = procTCPRow(host, port, inode)
	} else {
		tcp6 = procTCPRow(host, port, inode)
	}
	writeHealthFixture(t, filepath.Join(f.dir, "net", "tcp"), tcp)
	writeHealthFixture(t, filepath.Join(f.dir, "net", "tcp6"), tcp6)
	if own {
		if err := os.Symlink("socket:["+inode+"]", filepath.Join(f.dir, "fd", inode)); err != nil {
			t.Fatal(err)
		}
	}
}

func fixtureHealthServer(t *testing.T, release string, calls *atomic.Int32, after func(string)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("X-WorkBuddy-Release", release)
		fmt.Fprintf(w, `{"ready":true,"release":%q}`, release)
		if after != nil {
			after(r.URL.Path)
		}
	}))
}

// Exercise discover -> target cwd/config/environment -> fd/net ownership ->
// readyz/healthz. Merely passing an address directly to probe would miss B2.
func TestContainerHealthUsesTargetEnvironmentAndCWD(t *testing.T) {
	for _, environmentOverride := range []bool{false, true} {
		t.Run(fmt.Sprint(environmentOverride), func(t *testing.T) {
			var targetCalls, peerCalls atomic.Int32
			peer := fixtureHealthServer(t, "same-release", &peerCalls, nil)
			defer peer.Close()
			target := fixtureHealthServer(t, "same-release", &targetCalls, nil)
			defer target.Close()
			peerAddress, targetAddress := strings.TrimPrefix(peer.URL, "http://"), strings.TrimPrefix(target.URL, "http://")
			t.Setenv("WB2A_LISTEN", peerAddress) // health subprocess environment is deliberately wrong
			listen := targetAddress
			environment := "WB2A_LISTEN=\x00OTHER_FIXTURE_FIELD=not-retained\x00"
			if environmentOverride {
				listen = peerAddress
				environment = "WB2A_LISTEN=" + targetAddress + "\x00OTHER_FIXTURE_FIELD=not-retained\x00"
			}
			f := newHealthProcFixture(t, []string{"-config", "missing.json", "-config=config.json", "-release", "wrong", "--release=same-release"}, environment, fmt.Sprintf(`{"listen":%q}`, listen))
			f.listener(t, targetAddress, "42", true)
			if err := checkContainerProcessHealth(osHealthProcessFS{}, f.root, 999); err != nil {
				t.Fatal(err)
			}
			if targetCalls.Load() != 2 || peerCalls.Load() != 0 {
				t.Fatalf("queried wrong process: target=%d peer=%d", targetCalls.Load(), peerCalls.Load())
			}
		})
	}
}

func TestContainerHealthRejectsSharedNetnsPeerWithoutOwnedFD(t *testing.T) {
	for _, release := range []string{"same-release", ""} {
		t.Run("release="+release, func(t *testing.T) {
			var peerCalls atomic.Int32
			peer := fixtureHealthServer(t, release, &peerCalls, nil)
			defer peer.Close()
			address := strings.TrimPrefix(peer.URL, "http://")
			f := newHealthProcFixture(t, []string{"-release", release}, "WB2A_LISTEN="+address+"\x00", `{}`)
			f.listener(t, address, "77", false) // proc/net exposes the whole shared netns
			if err := checkContainerProcessHealth(osHealthProcessFS{}, f.root, 999); err == nil {
				t.Fatal("accepted peer-owned listener")
			}
			if peerCalls.Load() != 0 {
				t.Fatal("sent a health request to an unowned same/empty-release peer")
			}
		})
	}
}

type deniedHealthFS struct {
	osHealthProcessFS
	path string
}

func (f deniedHealthFS) Open(p string) (io.ReadCloser, error) {
	if p == f.path {
		return nil, os.ErrPermission
	}
	return f.osHealthProcessFS.Open(p)
}
func (f deniedHealthFS) ReadFile(p string) ([]byte, error) {
	if p == f.path {
		return nil, os.ErrPermission
	}
	return f.osHealthProcessFS.ReadFile(p)
}
func (f deniedHealthFS) Readlink(p string) (string, error) {
	if p == f.path {
		return "", os.ErrPermission
	}
	return f.osHealthProcessFS.Readlink(p)
}
func (f deniedHealthFS) ReadDir(p string) ([]os.DirEntry, error) {
	if p == f.path {
		return nil, os.ErrPermission
	}
	return f.osHealthProcessFS.ReadDir(p)
}
func (f deniedHealthFS) Stat(p string) (os.FileInfo, error) {
	if p == f.path {
		return nil, os.ErrPermission
	}
	return f.osHealthProcessFS.Stat(p)
}

func TestContainerHealthPermissionsAndUniqueProcessFailClosed(t *testing.T) {
	for _, denied := range []string{"environ", "cwd", "cmdline", "stat", "exe", "fd", "net/tcp"} {
		t.Run(denied, func(t *testing.T) {
			f := newHealthProcFixture(t, nil, "WB2A_LISTEN=127.0.0.1:17863\x00", `{}`)
			f.listener(t, "127.0.0.1:17863", "42", true)
			if err := checkContainerProcessHealth(deniedHealthFS{path: filepath.Join(f.dir, filepath.FromSlash(denied))}, f.root, 999); err == nil {
				t.Fatal("permission failure accepted")
			}
		})
	}
	t.Run("multiple", func(t *testing.T) {
		f := newHealthProcFixture(t, nil, "WB2A_LISTEN=127.0.0.1:17863\x00", `{}`)
		f.listener(t, "127.0.0.1:17863", "42", true)
		other := filepath.Join(f.root, "333")
		if err := os.Mkdir(other, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(f.exe, filepath.Join(other, "exe")); err != nil {
			t.Fatal(err)
		}
		writeHealthFixture(t, filepath.Join(other, "cmdline"), f.exe+"\x00-release\x00same-release\x00")
		if _, err := discoverHealthProcess(osHealthProcessFS{}, f.root, 999); err == nil {
			t.Fatal("ambiguous process accepted")
		}
	})
	t.Run("none", func(t *testing.T) {
		f := newHealthProcFixture(t, []string{"-healthcheck"}, "", `{}`)
		if _, err := discoverHealthProcess(osHealthProcessFS{}, f.root, 999); err == nil {
			t.Fatal("health helper selected as application")
		}
	})
}

func TestContainerHealthRejectsIdentityChangeDuringProbe(t *testing.T) {
	var f healthProcFixture
	var calls atomic.Int32
	s := fixtureHealthServer(t, "B", &calls, func(path string) {
		if path == "/healthz" {
			f.setStart(t, "9999")
		}
	})
	defer s.Close()
	address := strings.TrimPrefix(s.URL, "http://")
	f = newHealthProcFixture(t, []string{"-release=B"}, "WB2A_LISTEN="+address+"\x00", `{}`)
	f.listener(t, address, "42", true)
	if err := checkContainerProcessHealth(osHealthProcessFS{}, f.root, 999); err == nil {
		t.Fatal("PID lifetime change accepted")
	}
}

func TestHealthTCPEncodingAndWildcardFamilies(t *testing.T) {
	for _, tc := range []struct{ hex, ip string }{
		{"0100007F:45C7", "127.0.0.1"},
		{"00000000:45C7", "0.0.0.0"},
		{"00000000000000000000000001000000:45C7", "::1"},
		{"00000000000000000000000000000000:45C7", "::"},
	} {
		ip, port, err := parseHealthTCPAddress(tc.hex)
		if err != nil || ip.String() != tc.ip || port != 17863 {
			t.Fatalf("parse %s: %v %d %v", tc.hex, ip, port, err)
		}
	}
	for _, tc := range []struct{ configured, actual, want string }{
		{":17863", "0.0.0.0:17863", "127.0.0.1:17863"},
		{":17863", "[::]:17863", "[::1]:17863"},
		{"0.0.0.0:17863", "[::]:17863", "[::1]:17863"}, // Go dual-stack listener
		{"[::]:17863", "[::]:17863", "[::1]:17863"},
	} {
		f := newHealthProcFixture(t, nil, "", `{}`)
		f.listener(t, tc.actual, "42", true)
		got, err := ownedHealthListener(osHealthProcessFS{}, f.dir, tc.configured)
		if err != nil || got.address != tc.want {
			t.Fatalf("%s %s: %+v %v", tc.configured, tc.actual, got, err)
		}
	}
}

func TestHealthListenDefaultAndEmptyEnvironment(t *testing.T) {
	f := newHealthProcFixture(t, nil, "WB2A_LISTEN=\x00OTHER=discard\x00", `{}`)
	got, err := loadHealthProcessListen(osHealthProcessFS{}, f.dir, []string{f.exe})
	if err != nil || got != Default().Listen {
		t.Fatalf("default listen=%q %v", got, err)
	}
}

func TestContainerHealthUsesOwnedIPv6SocketInsteadOfSameReleaseIPv4Peer(t *testing.T) {
	for _, release := range []string{"B", ""} {
		t.Run("release="+release, func(t *testing.T) {
			listener, err := net.Listen("tcp6", "[::]:0")
			if err != nil {
				t.Skip("IPv6 unavailable in test environment")
			}
			port := listener.Addr().(*net.TCPAddr).Port
			var targetCalls, peerCalls atomic.Int32
			handler := func(counter *atomic.Int32) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					counter.Add(1)
					w.Header().Set("X-WorkBuddy-Release", release)
					fmt.Fprintf(w, `{"ready":true,"release":%q}`, release)
				})
			}
			target := httptest.NewUnstartedServer(handler(&targetCalls))
			_ = target.Listener.Close()
			target.Listener = listener
			target.Start()
			defer target.Close()
			peerListener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			if err != nil {
				t.Fatal(err)
			}
			peer := httptest.NewUnstartedServer(handler(&peerCalls))
			_ = peer.Listener.Close()
			peer.Listener = peerListener
			peer.Start()
			defer peer.Close()
			f := newHealthProcFixture(t, []string{"-release", release}, fmt.Sprintf("WB2A_LISTEN=:%d\x00", port), `{}`)
			f.listener(t, net.JoinHostPort("::", strconv.Itoa(port)), "42", true)
			writeHealthFixture(t, filepath.Join(f.dir, "net", "tcp"), procTCPRow("127.0.0.1", uint64(port), "77"))
			if err := checkContainerProcessHealth(osHealthProcessFS{}, f.root, 999); err != nil {
				t.Fatal(err)
			}
			if targetCalls.Load() != 2 || peerCalls.Load() != 0 {
				t.Fatalf("owned IPv6 target=%d unrelated IPv4 peer=%d", targetCalls.Load(), peerCalls.Load())
			}
		})
	}
}

func TestHealthConfigPermissionAndSocketChangeFailClosed(t *testing.T) {
	f := newHealthProcFixture(t, nil, "WB2A_LISTEN=127.0.0.1:17863\x00", `{}`)
	f.listener(t, "127.0.0.1:17863", "42", true)
	if _, err := discoverHealthProcess(deniedHealthFS{path: filepath.Join(f.cwd, "config.json")}, f.root, 999); err == nil {
		t.Fatal("config permission failure ignored")
	}
	target, err := discoverHealthProcess(osHealthProcessFS{}, f.root, 999)
	if err != nil {
		t.Fatal(err)
	}
	writeHealthFixture(t, filepath.Join(f.dir, "net", "tcp"), procTCPRow("127.0.0.1", 17863, "77"))
	if err := verifyHealthProcess(osHealthProcessFS{}, target); err == nil {
		t.Fatal("unowned replacement socket accepted")
	}
	writeHealthFixture(t, filepath.Join(f.dir, "net", "tcp"), procTCPRow("127.0.0.1", 17863, "42"))
	otherExecutable := filepath.Join(f.cwd, "other-executable")
	writeHealthFixture(t, otherExecutable, "different synthetic executable identity")
	if err := os.Remove(filepath.Join(f.dir, "exe")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherExecutable, filepath.Join(f.dir, "exe")); err != nil {
		t.Fatal(err)
	}
	if err := verifyHealthProcess(osHealthProcessFS{}, target); err == nil {
		t.Fatal("replacement executable accepted")
	}
}

func TestHealthConfigAbsoluteAndExplicitEmptyPaths(t *testing.T) {
	f := newHealthProcFixture(t, nil, "WB2A_LISTEN=\x00", `{}`)
	path := filepath.Join(f.cwd, "absolute.json")
	writeHealthFixture(t, path, `{"listen":"127.0.0.1:17863"}`)
	got, err := loadHealthProcessListen(osHealthProcessFS{}, f.dir, []string{f.exe, "-config=" + path})
	if err != nil || got != "127.0.0.1:17863" {
		t.Fatalf("absolute config=%q %v", got, err)
	}
	got, err = loadHealthProcessListen(osHealthProcessFS{}, f.dir, []string{f.exe, "-config="})
	if err != nil || got != Default().Listen {
		t.Fatalf("explicit env-only config=%q %v", got, err)
	}
}

func TestHealthInventoryUsesExecutableIdentityInsteadOfProcessName(t *testing.T) {
	for _, denyExecutable := range []bool{false, true} {
		t.Run(fmt.Sprint(denyExecutable), func(t *testing.T) {
			f := newHealthProcFixture(t, nil, "WB2A_LISTEN=127.0.0.1:17863\x00", `{}`)
			f.listener(t, "127.0.0.1:17863", "42", true)
			other := filepath.Join(f.root, "333")
			if err := os.MkdirAll(other, 0700); err != nil {
				t.Fatal(err)
			}
			// A same basename/argv is not proof of being this executable.
			helperExecutable := filepath.Join(f.cwd, "wb2api")
			writeHealthFixture(t, helperExecutable, "different inode")
			if err := os.Symlink(helperExecutable, filepath.Join(other, "exe")); err != nil {
				t.Fatal(err)
			}
			writeHealthFixture(t, filepath.Join(other, "cmdline"), f.exe+"\x00")
			writeHealthFixture(t, filepath.Join(other, "comm"), "gpg-agent\n")
			var fs healthProcessFS = deniedHealthFS{path: filepath.Join(other, "environ")}
			if denyExecutable {
				fs = deniedHealthFS{path: filepath.Join(other, "exe")}
			}
			_, err := discoverHealthProcess(fs, f.root, 999)
			if (err != nil) != denyExecutable {
				t.Fatalf("executable denied=%v: %v", denyExecutable, err)
			}
		})
	}
}

func TestHealthInventoryMissingExecutableWithLiveArgumentsFailsClosed(t *testing.T) {
	f := newHealthProcFixture(t, nil, "WB2A_LISTEN=127.0.0.1:17863\x00", `{}`)
	f.listener(t, "127.0.0.1:17863", "42", true)
	other := filepath.Join(f.root, "333")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	writeHealthFixture(t, filepath.Join(other, "cmdline"), "unknown-executable\x00")
	if _, err := discoverHealthProcess(osHealthProcessFS{}, f.root, 999); err == nil {
		t.Fatal("live unidentified process omitted from inventory")
	}
	writeHealthFixture(t, filepath.Join(other, "cmdline"), "")
	if _, err := discoverHealthProcess(osHealthProcessFS{}, f.root, 999); err != nil {
		t.Fatalf("empty kernel/zombie command line rejected: %v", err)
	}
}

func TestContainerHealthRechecksInventoryAndArgumentsAfterHTTP(t *testing.T) {
	for _, mutation := range []string{"duplicate", "arguments", "config"} {
		t.Run(mutation, func(t *testing.T) {
			var f healthProcFixture
			var calls atomic.Int32
			s := fixtureHealthServer(t, "B", &calls, func(path string) {
				if path != "/healthz" {
					return
				}
				switch mutation {
				case "duplicate":
					other := filepath.Join(f.root, "333")
					if err := os.Mkdir(other, 0700); err != nil {
						t.Error(err)
						return
					}
					if err := os.Symlink(f.exe, filepath.Join(other, "exe")); err != nil {
						t.Error(err)
						return
					}
					writeHealthFixture(t, filepath.Join(other, "cmdline"), f.exe+"\x00-release\x00B\x00")
				case "arguments":
					// Same PID, starttime and executable; exec/argument identity changed.
					writeHealthFixture(t, filepath.Join(f.dir, "cmdline"), f.exe+"\x00-release\x00C\x00")
				case "config":
					writeHealthFixture(t, filepath.Join(f.cwd, "config.json"), `{"listen":"127.0.0.1:1"}`)
				}
			})
			defer s.Close()
			address := strings.TrimPrefix(s.URL, "http://")
			environment := "WB2A_LISTEN=" + address + "\x00"
			if mutation == "config" {
				environment = ""
			}
			f = newHealthProcFixture(t, []string{"-release=B"}, environment, fmt.Sprintf(`{"listen":%q}`, address))
			f.listener(t, address, "42", true)
			if err := checkContainerProcessHealth(osHealthProcessFS{}, f.root, 999); err == nil {
				t.Fatal("health accepted identity/inventory change during HTTP")
			}
		})
	}
}

func TestContainerHealthRejectsCompetingListenerBeforeHTTP(t *testing.T) {
	var calls atomic.Int32
	s := fixtureHealthServer(t, "B", &calls, nil)
	defer s.Close()
	address := strings.TrimPrefix(s.URL, "http://")
	_, portText, _ := net.SplitHostPort(address)
	port, _ := strconv.ParseUint(portText, 10, 16)
	for _, competingIP := range []string{"127.0.0.1", "0.0.0.0", "::"} {
		t.Run(competingIP, func(t *testing.T) {
			f := newHealthProcFixture(t, []string{"-release=B"}, "WB2A_LISTEN="+address+"\x00", `{}`)
			f.listener(t, address, "42", true)
			file := "tcp"
			if net.ParseIP(competingIP).To4() == nil {
				file = "tcp6"
			}
			path := filepath.Join(f.dir, "net", file)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			writeHealthFixture(t, path, string(raw)+procTCPRow(competingIP, port, "77"))
			if err := checkContainerProcessHealth(osHealthProcessFS{}, f.root, 999); err == nil {
				t.Fatal("competing socket accepted")
			}
			if calls.Load() != 0 {
				t.Fatal("probed an endpoint with uncertain listener ownership")
			}
		})
	}
}

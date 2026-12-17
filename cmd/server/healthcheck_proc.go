package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type healthProcessFS interface {
	ReadDir(string) ([]os.DirEntry, error)
	Stat(string) (os.FileInfo, error)
	ReadFile(string) ([]byte, error)
	Readlink(string) (string, error)
	Open(string) (io.ReadCloser, error)
}

type osHealthProcessFS struct{}

func (osHealthProcessFS) ReadDir(p string) ([]os.DirEntry, error) { return os.ReadDir(p) }
func (osHealthProcessFS) Stat(p string) (os.FileInfo, error)      { return os.Stat(p) }
func (osHealthProcessFS) ReadFile(p string) ([]byte, error)       { return os.ReadFile(p) }
func (osHealthProcessFS) Readlink(p string) (string, error)       { return os.Readlink(p) }
func (osHealthProcessFS) Open(p string) (io.ReadCloser, error)    { return os.Open(p) }

type healthProcessTarget struct {
	dir, start, listen, release string
	executable                  os.FileInfo
	listener                    healthListener
	cmdline                     []byte
}
type healthListener struct{ inode, address string }

func checkContainerProcessHealth(fs healthProcessFS, root string, selfPID int) error {
	target, err := discoverHealthProcess(fs, root, selfPID)
	if err != nil {
		return err
	}
	if err = verifyHealthProcess(fs, target); err != nil {
		return err
	}
	if err = probeApplicationHealth(target.listener.address, target.release); err != nil {
		return err
	}
	// A shared-netns peer may bind the old address after the selected process
	// dies, even with the same/empty release. Confirm the same process and socket
	// still own the listener after both HTTP observations.
	if err = verifyHealthProcess(fs, target); err != nil {
		return err
	}
	// Re-inventory too: verifying only the selected PID would miss a second
	// application appearing while the health requests were in flight.
	current, err := discoverHealthProcess(fs, root, selfPID)
	if err != nil {
		return err
	}
	if current.dir != target.dir || current.start != target.start || current.release != target.release ||
		current.listen != target.listen || current.listener != target.listener ||
		!os.SameFile(current.executable, target.executable) || !bytes.Equal(current.cmdline, target.cmdline) {
		return errors.New("application health identity changed during probe")
	}
	return verifyHealthProcess(fs, current)
}

func discoverHealthProcess(fs healthProcessFS, root string, selfPID int) (*healthProcessTarget, error) {
	exe, err := fs.Stat(filepath.Join(root, "self", "exe"))
	if err != nil {
		return nil, errors.New("cannot identify healthcheck executable")
	}
	entries, err := fs.ReadDir(root)
	if err != nil {
		return nil, errors.New("cannot inspect application process")
	}
	var target *healthProcessTarget
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == selfPID {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		info, err := fs.Stat(filepath.Join(dir, "exe"))
		if os.IsNotExist(err) {
			// A vanished process or an empty kernel/zombie command line is
			// distinguishable from an executable whose identity is unknown.
			raw, readErr := fs.ReadFile(filepath.Join(dir, "cmdline"))
			if os.IsNotExist(readErr) || readErr == nil && len(bytes.Trim(raw, "\x00")) == 0 {
				continue
			}
			return nil, errors.New("cannot prove application process inventory")
		}
		if err != nil {
			return nil, errors.New("cannot prove application process inventory")
		}
		if !os.SameFile(exe, info) {
			continue
		}
		raw, err := fs.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil {
			return nil, errors.New("cannot read application arguments")
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		helper, _ := strconv.ParseBool(processFlag(args, "healthcheck", "false"))
		preflight, _ := strconv.ParseBool(processFlag(args, "preflight", "false"))
		if helper || preflight {
			continue
		}
		if target != nil {
			return nil, errors.New("multiple application processes; health identity ambiguous")
		}
		start, err := healthProcessStart(fs, dir)
		if err != nil {
			return nil, err
		}
		listen, err := loadHealthProcessListen(fs, dir, args)
		if err != nil {
			return nil, err
		}
		listener, err := ownedHealthListener(fs, dir, listen)
		if err != nil {
			return nil, err
		}
		target = &healthProcessTarget{dir: dir, start: start, listen: listen, release: processFlag(args, "release", ""), executable: info, listener: listener, cmdline: bytes.Clone(raw)}
	}
	if target == nil {
		return nil, errors.New("application process unavailable")
	}
	return target, nil
}

func healthProcessStart(fs healthProcessFS, dir string) (string, error) {
	raw, err := fs.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return "", errors.New("cannot identify application process lifetime")
	}
	// comm may contain spaces and parentheses. Fields after its final ')' begin
	// at field 3 (state); starttime is field 22, index 19 in this suffix.
	end := strings.LastIndexByte(string(raw), ')')
	if end < 0 {
		return "", errors.New("invalid application process identity")
	}
	fields := strings.Fields(string(raw[end+1:]))
	if len(fields) <= 19 {
		return "", errors.New("invalid application process identity")
	}
	if _, err := strconv.ParseUint(fields[19], 10, 64); err != nil {
		return "", errors.New("invalid application process identity")
	}
	return fields[19], nil
}

func loadHealthProcessListen(fs healthProcessFS, dir string, args []string) (string, error) {
	cwd, err := fs.Readlink(filepath.Join(dir, "cwd"))
	if err != nil || !filepath.IsAbs(cwd) || strings.HasSuffix(cwd, " (deleted)") {
		return "", errors.New("cannot identify application working directory")
	}
	configPath := processFlag(args, "config", "config.json")
	if configPath != "" && !filepath.IsAbs(configPath) {
		configPath = filepath.Join(cwd, configPath)
	}
	// Parse only the needed field. Load would apply this health subprocess's
	// environment, which may differ from a wrapper's final server environment.
	config := struct {
		Listen string `json:"listen"`
	}{Listen: Default().Listen}
	if configPath != "" {
		raw, readErr := fs.ReadFile(configPath)
		if readErr == nil {
			if json.Unmarshal(raw, &config) != nil {
				return "", errors.New("cannot parse application health configuration")
			}
		} else if !os.IsNotExist(readErr) {
			return "", errors.New("cannot read application health configuration")
		}
	}
	listen, err := healthProcessListenEnv(fs, filepath.Join(dir, "environ"))
	if err != nil {
		return "", err
	}
	if listen != "" {
		config.Listen = listen
	}
	if !strings.HasPrefix(config.Listen, ":") && !strings.Contains(config.Listen, ":") {
		config.Listen = ":" + config.Listen
	}
	return config.Listen, nil
}

func healthProcessListenEnv(fs healthProcessFS, path string) (string, error) {
	f, err := fs.Open(path)
	if err != nil {
		return "", errors.New("cannot read application listen environment")
	}
	defer f.Close()
	// Never retain, log or return the full environment. Only WB2A_LISTEN is
	// whitelisted; credential entries are discarded inside this process.
	r := bufio.NewReader(io.LimitReader(f, (1<<20)+1))
	var listen string
	total := 0
	seen := false
	for {
		entry, readErr := r.ReadBytes(0)
		total += len(entry)
		if total > 1<<20 {
			return "", errors.New("application listen environment exceeds limit")
		}
		entry = bytes.TrimSuffix(entry, []byte{0})
		if bytes.HasPrefix(entry, []byte("WB2A_LISTEN=")) {
			value := string(entry[len("WB2A_LISTEN="):])
			if seen && listen != value {
				return "", errors.New("application listen environment ambiguous")
			}
			listen, seen = value, true
		}
		if readErr == io.EOF {
			return listen, nil
		}
		if readErr != nil {
			return "", errors.New("cannot read application listen environment")
		}
	}
}

func ownedHealthListener(fs healthProcessFS, dir, listen string) (healthListener, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return healthListener{}, errors.New("invalid application health listen address")
	}
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNumber == 0 || (host != "" && host != "localhost" && net.ParseIP(host) == nil) {
		return healthListener{}, errors.New("application listen endpoint cannot be proven")
	}
	fds, err := fs.ReadDir(filepath.Join(dir, "fd"))
	if err != nil {
		return healthListener{}, errors.New("cannot inspect application socket ownership")
	}
	owned := map[string]bool{}
	for _, fd := range fds {
		link, err := fs.Readlink(filepath.Join(dir, "fd", fd.Name()))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return healthListener{}, errors.New("cannot prove application socket ownership")
		}
		if strings.HasPrefix(link, "socket:[") && strings.HasSuffix(link, "]") {
			owned[strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")] = true
		}
	}
	var found, listeners []healthListener
	for _, family := range []string{"tcp", "tcp6"} {
		raw, err := fs.ReadFile(filepath.Join(dir, "net", family))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return healthListener{}, errors.New("cannot inspect application TCP listeners")
		}
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) <= 9 || fields[3] != "0A" {
				continue
			}
			ip, localPort, err := parseHealthTCPAddress(fields[1])
			if err != nil {
				return healthListener{}, err
			}
			if localPort != portNumber {
				continue
			}
			listeners = append(listeners, healthListener{inode: fields[9], address: net.JoinHostPort(ip.String(), port)})
			if !owned[fields[9]] || !healthListenIPMatches(host, ip) {
				continue
			}
			probeIP := ip
			if ip.IsUnspecified() {
				if family == "tcp6" {
					probeIP = net.ParseIP("::1")
				} else {
					probeIP = net.ParseIP("127.0.0.1")
				}
			}
			found = append(found, healthListener{inode: fields[9], address: net.JoinHostPort(probeIP.String(), port)})
		}
	}
	if len(found) != 1 {
		return healthListener{}, errors.New("application listener ownership unavailable or ambiguous")
	}
	probeHost, _, _ := net.SplitHostPort(found[0].address)
	probeIP := net.ParseIP(probeHost)
	for _, listener := range listeners {
		if listener.inode == found[0].inode {
			continue
		}
		peerHost, _, _ := net.SplitHostPort(listener.address)
		peerIP := net.ParseIP(peerHost)
		sameFamily := (probeIP.To4() == nil) == (peerIP.To4() == nil)
		// SO_REUSEPORT or a wildcard peer can answer on the probed endpoint
		// while our selected socket remains alive. An IPv6 wildcard may be
		// dual-stack; proc/net alone cannot prove its IPV6_V6ONLY setting.
		if sameFamily && (peerIP.IsUnspecified() || peerIP.Equal(probeIP)) ||
			probeIP.To4() != nil && peerIP.IsUnspecified() {
			return healthListener{}, errors.New("application health endpoint has competing listeners")
		}
	}
	return found[0], nil
}

func healthListenIPMatches(host string, actual net.IP) bool {
	if host == "" {
		return actual.IsUnspecified()
	}
	if host == "localhost" {
		return actual.IsLoopback()
	}
	want := net.ParseIP(host)
	if want == nil {
		return false
	}
	// Go may implement an IPv4 wildcard with one dual-stack IPv6 socket. Probe
	// the actual socket family, rather than assuming an IPv4 peer is its owner.
	if want.IsUnspecified() {
		return actual.IsUnspecified()
	}
	return want.Equal(actual)
}

func parseHealthTCPAddress(address string) (net.IP, uint64, error) {
	host, port, ok := strings.Cut(address, ":")
	if !ok || (len(host) != 8 && len(host) != 32) {
		return nil, 0, errors.New("invalid application TCP listener address")
	}
	ip := make(net.IP, len(host)/2)
	// Linux exposes addresses as native-endian 32-bit words, including tcp6.
	for i := 0; i < len(host); i += 8 {
		word, err := strconv.ParseUint(host[i:i+8], 16, 32)
		if err != nil {
			return nil, 0, errors.New("invalid application TCP listener address")
		}
		binary.NativeEndian.PutUint32(ip[i/2:i/2+4], uint32(word))
	}
	number, err := strconv.ParseUint(port, 16, 16)
	if err != nil {
		return nil, 0, errors.New("invalid application TCP listener port")
	}
	return ip, number, nil
}

func verifyHealthProcess(fs healthProcessFS, target *healthProcessTarget) error {
	exe, err := fs.Stat(filepath.Join(target.dir, "exe"))
	if err != nil || !os.SameFile(exe, target.executable) {
		return errors.New("application process identity changed")
	}
	start, err := healthProcessStart(fs, target.dir)
	if err != nil || start != target.start {
		return errors.New("application process lifetime changed")
	}
	cmdline, err := fs.ReadFile(filepath.Join(target.dir, "cmdline"))
	if err != nil || !bytes.Equal(cmdline, target.cmdline) {
		return errors.New("application process arguments changed")
	}
	listener, err := ownedHealthListener(fs, target.dir, target.listen)
	if err != nil || listener != target.listener {
		return errors.New("application listener ownership changed")
	}
	return nil
}

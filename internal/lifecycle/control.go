package lifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
)

// ListenControl retains exclusive socket ownership for the listener's lifetime.
// Linux may reclaim a refused stale socket under that lock; all uncertain or
// live owners fail closed. The parent directory must belong to the service user
// and must not be writable by group/others (0700 is recommended).
func ListenControl(path string, handler http.Handler) (*http.Server, error) {
	s, _, err := ListenControlWithErrors(path, handler)
	return s, err
}

// ListenControlWithErrors adds process supervision without changing the wire
// protocol. The buffered result is sent once, then closed. Shutdown reports nil.
func ListenControlWithErrors(path string, handler http.Handler) (*http.Server, <-chan error, error) {
	l, err := listenControlSocket(path)
	if err != nil {
		return nil, nil, err
	}
	if err = os.Chmod(path, 0600); err != nil {
		return nil, nil, errors.Join(err, l.Close())
	}
	s, done := serveControl(l, handler)
	return s, done, nil
}

func serveControl(l net.Listener, handler http.Handler) (*http.Server, <-chan error) {
	s := &http.Server{Handler: handler, ReadHeaderTimeout: 5e9, MaxHeaderBytes: 8192}
	done := make(chan error, 1)
	go func() {
		err := s.Serve(l)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		done <- err
		close(done)
	}()
	return s, done
}

// Control is available only on the private Unix socket, not public HTTP routes.
func Control(release string, foreground *Gate, ready func() bool, finalize func() error, stop func()) http.Handler {
	return ControlWithOptions(release, foreground, ready, finalize, stop, ControlOptions{})
}

// ControlOptions enables opt-in overlap controls. Callbacks must acquire their
// shared ownership before returning; a failed promotion keeps dispatch paused.
type ControlOptions struct {
	Status             func() map[string]any
	ActivateBackground func() error
	ActivateManagement func() error
	// BeforeQuiesce runs with foreground drained and new background work
	// paused. Failure is reversible via resume. Finalize still rechecks state.
	BeforeQuiesce func() error
	// A second resume after standby exits can flush owner-only work that was
	// deferred while both were registered. Never block admission on its success.
	AfterResume func()
}

func ControlWithOptions(release string, foreground *Gate, ready func() bool, finalize func() error, stop func(), options ControlOptions) http.Handler {
	m := http.NewServeMux()
	var mu sync.Mutex
	stopping := false
	m.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		p, n := foreground.Status()
		b, tasks := Default.Status()
		currentReady := ready()
		status := map[string]any{}
		if options.Status != nil {
			for key, value := range options.Status() {
				status[key] = value
			}
		}
		status["release"], status["paused"], status["active"] = release, p, n
		status["background_paused"], status["background"], status["ready"] = b, tasks, currentReady
		_ = json.NewEncoder(w).Encode(status)
	})
	m.HandleFunc("POST /{action}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if stopping {
			http.Error(w, "already stopping", 409)
			return
		}
		if r.URL.Query().Get("release") != release {
			http.Error(w, "release mismatch", 409)
			return
		}
		switch r.PathValue("action") {
		case "pause-background", "activate-background", "activate-management":
			var status map[string]any
			if options.Status != nil {
				status = options.Status()
			}
			if status["mode"] != "overlap" || status["overlap_protocol"] != 1 {
				http.Error(w, "overlap protocol unavailable", http.StatusConflict)
				return
			}
			switch r.PathValue("action") {
			case "pause-background":
				Default.Pause()
			case "activate-background":
				if options.ActivateBackground == nil {
					http.Error(w, "background promotion unavailable", http.StatusConflict)
					return
				}
				if err := options.ActivateBackground(); err != nil {
					http.Error(w, "background promotion failed", http.StatusConflict)
					return
				}
				Default.Resume()
			case "activate-management":
				if options.ActivateManagement == nil {
					http.Error(w, "management promotion unavailable", http.StatusConflict)
					return
				}
				if err := options.ActivateManagement(); err != nil {
					http.Error(w, "management promotion failed", http.StatusConflict)
					return
				}
			}
		case "pause":
			foreground.Pause()
		case "quiesce":
			p, n := foreground.Status()
			if !p || n != 0 {
				http.Error(w, "foreground not drained", 409)
				return
			}
			Default.Pause()
			if options.BeforeQuiesce != nil && options.BeforeQuiesce() != nil {
				http.Error(w, "handoff preparation failed; release remains paused", http.StatusConflict)
				return
			}
		case "resume":
			var status map[string]any
			if options.Status != nil {
				status = options.Status()
			}
			if status["mode"] != "overlap" || status["background_owner"] == true {
				Default.Resume()
			}
			foreground.Resume()
			if options.AfterResume != nil {
				options.AfterResume()
			}
		case "stop":
			p, n := foreground.Status()
			b, tasks := Default.Status()
			if !p || !b || n != 0 || tasks != 0 {
				http.Error(w, "not drained", 409)
				return
			}
			if err := finalize(); err != nil {
				http.Error(w, "final commit failed; release remains paused", 500)
				return
			}
			stopping = true
			// The process may exit before net/http writes a chunked terminator.
			// A fixed-length flushed acknowledgment remains complete on close.
			w.Header().Set("Content-Length", "3")
			fmt.Fprintln(w, "ok")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			stop()
			return
		default:
			http.Error(w, "unknown action", 404)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	return m
}

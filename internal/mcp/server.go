package mcp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// maxBody bounds a request body: MCP messages are small, and an unbounded read
// would be a trivial memory-exhaustion vector even on loopback.
const maxBody = 1 << 20 // 1 MiB

// Server is the loopback MCP HTTP server. Serve runs the accept loop and returns
// when its context is cancelled (graceful Shutdown); it never blocks the daemon.
type Server struct {
	h  *handler
	ui http.Handler
}

// New builds a Server. reader is the read surface (*store.Store), ctrl the
// control surface (*scheduler.Scheduler), and taskID the canonical key→id
// formatter (engine.TaskID) so the id format is not duplicated here.
func New(reader Reader, ctrl Controller, taskID func(string) string, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{h: &handler{reader: reader, ctrl: ctrl, taskID: taskID, log: log, now: time.Now}}
}

// WithDeadlines wires the reporter that tells the task view which bounds a task
// is racing. Optional and chainable: without it the view simply omits those
// fields, so a caller with no workflow handy still gets a valid view.
func (s *Server) WithDeadlines(d Deadlines) *Server {
	s.h.deadlines = d
	return s
}

// WithAwaiting wires the reporter that tells the task view which step a halted
// task is waiting on. Optional and chainable: without it the view omits the
// field, and promote_task refuses every key.
func (s *Server) WithAwaiting(a Awaiting) *Server {
	s.h.awaiting = a
	return s
}

// WithIssueURL wires the reporter that tells the task view where a key links.
// Optional and chainable: without it, or when it returns "", the view omits
// issue_url and the dashboard shows the key as plain text.
func (s *Server) WithIssueURL(u IssueURL) *Server {
	s.h.issueURL = u
	return s
}

// WithMessaging wires message_task: the backend that delivers the text, the
// audit trail that records it, and the predicate that refuses a task the
// scheduler considers settled (no live drive to talk to). Optional and
// chainable: without it message_task is a tool error, never a nil dereference.
func (s *Server) WithMessaging(m Messenger, a Auditor, settled Settled) *Server {
	s.h.messenger, s.h.auditor, s.h.settled = m, a, settled
	return s
}

// WithUI mounts a read-only dashboard at /ui and /ui/ on the listener Serve
// runs. Optional and chainable: call it before Serve. A nil handler mounts
// nothing, so GET /ui/ falls through to the MCP handler and stays 405.
func (s *Server) WithUI(h http.Handler) *Server {
	s.ui = h
	return s
}

// mux is the handler Serve runs. The dashboard is registered before the MCP
// routes; a nil UI leaves /mcp and / as the only routes.
func (s *Server) mux() *http.ServeMux {
	mux := http.NewServeMux()
	if s.ui != nil {
		mux.Handle("/ui", s.ui)
		mux.Handle("/ui/", s.ui)
	}
	mux.HandleFunc("/mcp", s.handleHTTP)
	mux.HandleFunc("/", s.handleHTTP)
	return mux
}

// Serve runs the HTTP server on ln until ctx is cancelled, then shuts it down
// gracefully. It returns a non-nil error only on an unexpected serve failure.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	// Derive request contexts from the daemon ctx so a shutdown cancels in-flight
	// handlers — otherwise a handler blocked submitting a scheduler command (its
	// only escape watches the request ctx) would wedge until the client hangs up.
	srv := &http.Server{
		Handler:     s.mux(),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// handleHTTP reads one JSON-RPC message and writes its response. Every request is
// recover-wrapped so a handler panic never crosses back into the daemon ("no
// panics in the daemon path").
func (s *Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	// MCP client->server messages are POSTed; GET is reserved for the SSE stream
	// we do not serve. Reject anything else rather than parse an empty body.
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	defer func() {
		if rec := recover(); rec != nil {
			s.h.log.Error("mcp handler panic", "recover", rec)
			_, _ = w.Write(mustMarshal(errResp(nil, codeInternal, "internal error")))
		}
	}()

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		_, _ = w.Write(mustMarshal(errResp(nil, codeParse, "read error")))
		return
	}
	resp, isNote := s.h.handle(r.Context(), body)
	if isNote {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	_, _ = w.Write(resp)
}

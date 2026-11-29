package taskservice

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/hszjj221/troupe/internal/taskagent"
	"github.com/hszjj221/troupe/internal/taskdb"
	"github.com/hszjj221/troupe/internal/taskengine"
	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskgit"
)

type Options struct {
	StateRoot string
	Store     *taskdb.Store
	Engine    *taskengine.Engine
}

type service struct {
	root   string
	store  *taskdb.Store
	engine *taskengine.Engine
	wake   chan struct{}
}

func Serve(ctx context.Context, opts Options) error {
	if runtime.GOOS != "darwin" {
		return errors.New("Troupe v0 requires macOS")
	}
	root, err := privateDirectory(opts.StateRoot)
	if err != nil {
		return err
	}
	socket := filepath.Join(root, socketName)
	if len(socket) >= 104 {
		return fmt.Errorf("Unix socket path is too long: %s", socket)
	}
	lock, err := acquire(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	if st, err := os.Lstat(socket); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("expected a Unix socket at %s", socket)
		}
		if err := os.Remove(socket); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	store := opts.Store
	if store == nil {
		store, err = taskdb.Open(filepath.Join(root, "tasks.sqlite"))
		if err != nil {
			return err
		}
		defer store.Close()
	}
	engine := opts.Engine
	if engine == nil {
		engine = taskengine.New(taskengine.Dependencies{Store: store, Roles: taskagent.New(), StateRoot: root})
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(socket, 0600); err != nil {
		return err
	}
	pidPath := filepath.Join(root, "daemon.pid")
	if err := os.WriteFile(pidPath, fmt.Appendf(nil, "%d\n", os.Getpid()), 0600); err != nil {
		return err
	}
	defer os.Remove(pidPath)
	s := &service{root: root, store: store, engine: engine, wake: make(chan struct{}, 1)}
	server := &http.Server{Handler: s.routes(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.schedule(runCtx) }()
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.Serve(listener) }()
	select {
	case err = <-serverErr:
	case <-ctx.Done():
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 12*time.Second)
	defer stop()
	shutErr := server.Shutdown(shutdown)
	<-done
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return errors.Join(err, shutErr)
}

func (s *service) schedule(ctx context.Context) {
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		if err := s.engine.Recover(ctx); err != nil {
			if ctx.Err() == nil {
				log.Printf("recover: %v", err)
			}
		} else {
			view, err := s.store.Next(ctx)
			if err == nil {
				if err := s.engine.Advance(ctx, view.Task.ID); err == nil {
					continue
				} else if ctx.Err() == nil {
					log.Printf("advance %s: %v", view.Task.ID, err)
				}
			} else if !errors.Is(err, taskdb.ErrNoTask) && ctx.Err() == nil {
				log.Printf("queue: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.wake:
		}
	}
}

func (s *service) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *service) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/ready", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("POST /v1/tasks", s.start)
	mux.HandleFunc("GET /v1/tasks/{id}", func(w http.ResponseWriter, r *http.Request) { s.status(w, r, r.PathValue("id"), http.StatusOK) })
	mux.HandleFunc("POST /v1/tasks/{id}/commands", s.change)
	return mux
}

func (s *service) start(w http.ResponseWriter, r *http.Request) {
	var input startRequest
	if err := receive(w, r, &input); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	goal := strings.TrimSpace(input.Goal)
	if goal == "" || !filepath.IsAbs(input.Repo) {
		fail(w, http.StatusBadRequest, errors.New("goal and absolute repository path are required"))
		return
	}
	repo, err := taskgit.Resolve(r.Context(), input.Repo)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if s.root == repo.Root || strings.HasPrefix(s.root, repo.Root+string(filepath.Separator)) {
		fail(w, http.StatusBadRequest, errors.New("the state directory must be outside the target repository"))
		return
	}
	config, err := taskagent.LoadProjectConfig(repo.Root)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	raw := make([]byte, 10)
	rand.Read(raw)
	id := hex.EncodeToString(raw)
	t := taskflow.Task{ID: id, Goal: goal, Repo: repo.Root, Base: repo.Head, CriteriaVersion: 1, DecisionLimit: config.MaxDecisions, Remaining: config.MaxTime, Policy: config.Policy}
	if err := s.store.Create(r.Context(), t); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	s.status(w, r, id, http.StatusCreated)
	s.notify()
}

func (s *service) change(w http.ResponseWriter, r *http.Request) {
	var change taskdb.Change
	if err := receive(w, r, &change); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	id := r.PathValue("id")
	var err error
	switch change.Kind {
	case "cancel":
		err = s.engine.Cancel(r.Context(), id)
	case "reply", "pause", "resume":
		err = s.store.Command(r.Context(), id, change)
	default:
		err = errors.New("unsupported command")
	}
	if err != nil {
		code := http.StatusConflict
		if errors.Is(err, taskdb.ErrNotFound) {
			code = http.StatusNotFound
		}
		fail(w, code, err)
		return
	}
	s.status(w, r, id, http.StatusOK)
	s.notify()
}

func (s *service) status(w http.ResponseWriter, r *http.Request, id string, code int) {
	view, err := s.store.View(r.Context(), id)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, taskdb.ErrNotFound) {
			code = http.StatusNotFound
		}
		fail(w, code, err)
		return
	}
	respond(w, code, view)
}

func fail(w http.ResponseWriter, status int, err error) {
	respond(w, status, problem{Error: err.Error()})
}

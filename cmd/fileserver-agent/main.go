// fileserver-agent runs on the workspaces' Samba VM (aiaas-deployment, tasks/fileserver.yaml) and keeps it in the state llm-management-api pushes: directories with XFS project quotas, one share per directory, one Samba user per session. HTTPS with the VM's own certificate, which the service pins; bearer token from a file.
//
//	fileserver-agent -listen :8443 -cert /etc/fileserver-agent/tls.crt -key /etc/fileserver-agent/tls.key -token-file /etc/fileserver-agent/token
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver/agent"
)

type execRunner struct{}

func (execRunner) Run(ctx context.Context, stdin string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		// Arguments never hold a password (smbpasswd reads it from stdin), so they may be in the error.
		return out.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func main() {
	listen := flag.String("listen", ":8443", "address of the HTTPS listener")
	cert := flag.String("cert", "/etc/fileserver-agent/tls.crt", "TLS certificate")
	key := flag.String("key", "/etc/fileserver-agent/tls.key", "TLS key")
	tokenFile := flag.String("token-file", "/etc/fileserver-agent/token", "bearer token of llm-management-api")
	root := flag.String("root", "/srv/data", "data volume")
	forceUser := flag.String("force-user", "ubuntu", "owner of all files on the server (uid 1000)")
	metrics := flag.String("metrics-file", "/var/lib/prometheus/node-exporter/fileserver.prom", "node-exporter textfile, empty for none")
	dfree := flag.String("dfree-file", "/var/lib/fileserver-agent/dfree", "size and free space per share for Samba's dfree command (fileserver-dfree), empty for none")
	flag.Parse()

	zl, _ := zap.NewProduction()
	log := zl.Sugar()
	defer func() { _ = log.Sync() }()

	token, err := os.ReadFile(*tokenFile)
	if err != nil || len(strings.TrimSpace(string(token))) < 32 {
		log.Fatalw("token missing or shorter than 32 characters", "file", *tokenFile, "error", err)
	}
	if st, err := os.Stat(*root); err != nil || !st.IsDir() {
		log.Fatalw("data volume not mounted", "root", *root, "error", err)
	}
	a, err := agent.New(agent.Config{
		Root:        filepath.Clean(*root),
		ForceUser:   *forceUser,
		ProjIDFile:  filepath.Join(*root, ".aiaas", "projid"),
		FirstProjID: 1000,
		Grace:       2 * time.Minute,
		MetricsFile: *metrics,
		DfreeFile:   *dfree,
	}, execRunner{})
	if err != nil {
		log.Fatalw("agent", "error", err)
	}

	srv := &http.Server{Addr: *listen, Handler: agent.Handler(a, strings.TrimSpace(string(token)), log), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Infow("fileserver agent listening", "addr", *listen, "root", *root)
	if err := srv.ListenAndServeTLS(*cert, *key); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalw("listener", "error", err)
	}
}

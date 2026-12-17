package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/migrate"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// runMigrate is the half of `oac migrate` that runs in a one-off container of the server,
// with its settings. export writes the stream to stdout; import reads it from stdin and
// prints the report. Workspaces are read from Docker sandboxes and written to E2B ones.
func runMigrate(mode, dsn, dataDir, provider string, docker sandbox.DockerConfig, e2b sandbox.E2BConfig) error {
	if dsn == "" || strings.TrimSpace(dataDir) == "" {
		return errors.New("-migrate needs the database (-dsn or OAC_MYSQL_DSN) and the data directory (-data-dir or OAC_DATA_DIR)")
	}
	ctx := context.Background()
	db, err := store.OpenMySQL(ctx, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	switch mode {
	case "export":
		var ws migrate.WorkspaceReader
		if provider == "docker" {
			p, err := sandbox.NewDockerProvider(docker)
			if err != nil {
				return err
			}
			ws = p
		}
		out := bufio.NewWriterSize(os.Stdout, 1<<20)
		if err := migrate.Export(ctx, out, db, dataDir, ws); err != nil {
			return err
		}
		return out.Flush()
	case "import":
		var ws migrate.WorkspaceWriter
		if provider == "e2b" {
			p, err := sandbox.NewE2BProvider(e2b)
			if err != nil {
				return err
			}
			ws = p
		}
		_, err := migrate.Import(ctx, bufio.NewReaderSize(os.Stdin, 1<<20), os.Stdout, db, dataDir, ws)
		return err
	}
	return fmt.Errorf("-migrate must be export or import, got %q", mode)
}

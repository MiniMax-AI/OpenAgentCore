// Command oac-feishu is the Feishu (Lark) plugin of OpenAgentCore: it connects Feishu bots
// to Agents. It runs beside oac-server, which forwards /v1/plugins/feishu/ to it when started
// with -plugin feishu=http://<this process>, and it shares the server's MySQL database.
package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
	"github.com/MiniMax-AI/OpenAgentCore/plugins/feishu"
)

func main() {
	log.SetOutput(telemetry.NewScrubbingWriter(os.Stderr))
	listen := flag.String("listen", ":8090", "HTTP listen address; the server's -plugin feishu=... points here")
	serverURL := flag.String("server-url", os.Getenv("OAC_SERVER_URL"), "the OAC server, e.g. http://server:8080")
	dsn := flag.String("dsn", os.Getenv("OAC_MYSQL_DSN"), "MySQL 8.0 DSN of the server's database")
	flag.Parse()
	if *serverURL == "" {
		log.Fatal("-server-url or OAC_SERVER_URL is required")
	}
	if *dsn == "" {
		log.Fatal("-dsn or OAC_MYSQL_DSN is required")
	}
	// The server turns OAC_MASTER_KEY into its key the same way.
	if os.Getenv("OAC_MASTER_KEY") == "" {
		log.Fatal("OAC_MASTER_KEY is required: app secrets are stored encrypted with it")
	}
	masterKey := sha256.Sum256([]byte(os.Getenv("OAC_MASTER_KEY")))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := store.OpenMySQL(ctx, *dsn)
	if err != nil {
		log.Fatalf("open mysql: %v", err)
	}
	defer db.Close()
	svc, err := feishu.New(feishu.Config{
		DB: db, ServerURL: *serverURL, PluginToken: os.Getenv("OAC_PLUGIN_TOKEN"), MasterKey: masterKey[:],
		NotifyNewBots: os.Getenv("OAC_FEISHU_NOTIFY_NEW_BOTS") == "1",
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := svc.Start(ctx); err != nil {
		log.Fatalf("start: %v", err)
	}
	defer svc.Close()

	srv := &http.Server{Addr: *listen, Handler: svc.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Printf("oac-feishu listening on %s, server %s", *listen, *serverURL)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("listen: %v", err)
	}
}

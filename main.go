package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	configPath := flag.String("config", "./config.json", "path to config file")
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatal(err)
	}
	m, err := NewManager(cfg)
	if err != nil {
		log.Fatal(err)
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "sandbox", Version: "1.0.0"}, &mcp.ServerOptions{
		Instructions: "Docker sandboxes. sandbox_init returns an integer id the other tools require. " +
			"Relative paths resolve against /workspace. Oversized command output keeps head+tail. " +
			"Idle sandboxes are auto-removed.",
	})
	registerTools(server, m)

	mcpHandler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server }, nil)

	mux := http.NewServeMux()
	mux.Handle(cfg.MCPPath, recordHost(mcpHandler))
	mux.HandleFunc("GET /files/{id}/{filename}", m.serveFile)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	m.reap()
	go m.reapLoop(ctx)
	go func() {
		if err := m.ensureImage(context.Background(), cfg.DefaultImage); err != nil {
			log.Printf("pre-pull %s: %v", cfg.DefaultImage, err)
		}
	}()

	srv := &http.Server{Addr: fmt.Sprintf(":%d", cfg.Port), Handler: mux}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("sandbox MCP server on :%d (mcp: %s, files: /files/), idle timeout %s",
		cfg.Port, cfg.MCPPath, cfg.IdleTimeout())
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

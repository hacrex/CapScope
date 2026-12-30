package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"capscope/internal/auth"
	"capscope/internal/mcp"
	"capscope/internal/store"
)

// runMCP runs the MCP (Model Context Protocol) server over stdio.
func runMCP(log *slog.Logger) error {
	path := os.Getenv("DB_PATH")
	if path == "" {
		path = "/data/capscope.db"
	}
	st, err := store.OpenReadOnly(path)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	sessions := auth.SessionFile(path + ".sessions")
	srv := mcp.New(st, sessions, log)
	srv.Version = version
	srv.Token = os.Getenv("CAPSCOPE_MCP_TOKEN")
	srv.AllowSQL = os.Getenv("CAPSCOPE_MCP_SQL") == "true"

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Info("capscope mcp server starting over stdio")
	if err := srv.Run(ctx); err != nil && err != context.Canceled {
		return err
	}
	log.Info("capscope mcp server stopped")
	return nil
}

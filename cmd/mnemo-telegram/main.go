// Command mnemo-telegram is a Telegram frontend for a mnemo server. It talks to mnemo only through its HTTP client API,
// so the server needs no Telegram settings: leave TELEGRAM_TOKEN empty there and run this next to it.
//
//	TELEGRAM_TOKEN      bot token (required)
//	ALLOWED_USER_IDS    comma-separated Telegram user IDs allowed to talk to the bot (required)
//	MNEMO_URL           the server, default http://127.0.0.1:8080
//	MNEMO_API_KEY       the server's API_KEY (required)
//	TELEGRAM_RICH       true (default) sends replies as rich messages (tables, LaTeX)
//	TELEGRAM_API_BASE   default https://api.telegram.org
//	OFFSET_FILE         where the polling position is kept, default ./tg_offset
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"mnemo/internal/telegram"
	"mnemo/internal/tgbridge"
)

var version = "dev"

func main() { os.Exit(run()) }

func fail(format string, a ...any) int {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	return 1
}

func run() int {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println(version)
		return 0
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
	token, key := os.Getenv("TELEGRAM_TOKEN"), os.Getenv("MNEMO_API_KEY")
	if token == "" || key == "" {
		return fail("TELEGRAM_TOKEN and MNEMO_API_KEY are required")
	}
	allowed := map[int64]bool{}
	for _, f := range strings.FieldsFunc(os.Getenv("ALLOWED_USER_IDS"), func(r rune) bool { return r == ',' || r == ' ' }) {
		id, err := strconv.ParseInt(f, 10, 64)
		if err != nil || id <= 0 {
			return fail("ALLOWED_USER_IDS: %q is not a Telegram user ID", f)
		}
		allowed[id] = true
	}
	base := strings.TrimRight(os.Getenv("TELEGRAM_API_BASE"), "/")
	if base == "" {
		base = "https://api.telegram.org"
	}
	url := os.Getenv("MNEMO_URL")
	if url == "" {
		url = "http://127.0.0.1:8080"
	}
	offset := os.Getenv("OFFSET_FILE")
	if offset == "" {
		offset = "tg_offset"
	}
	rich := true
	if v := strings.ToLower(os.Getenv("TELEGRAM_RICH")); v == "false" || v == "0" || v == "off" {
		rich = false
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	b := tgbridge.New(telegram.New(token, base), &tgbridge.API{Base: url, Key: key, HC: &http.Client{}},
		tgbridge.Config{Allowed: allowed, Rich: rich, OffsetFile: offset})
	slog.Info("starting", "version", version, "mnemo", url)
	if err := b.Run(ctx); err != nil {
		return fail("%v", err)
	}
	return 0
}

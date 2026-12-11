package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/mayankdev-oss/termix/client/api"
	clientauth "github.com/mayankdev-oss/termix/client/auth"
	"github.com/mayankdev-oss/termix/client/tui"
)

const defaultServerURL = "https://termix-chat.fly.dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "termix: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("termix", flag.ContinueOnError)
	serverFlag := fs.String("server", "", "Termix server URL (overrides TERMIX_SERVER_URL and saved session)")
	showVersion := fs.Bool("version", false, "Print version and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *showVersion {
		fmt.Printf("termix %s\n", tui.Version)
		return nil
	}

	store, err := clientauth.NewDefaultStore()
	if err != nil {
		return err
	}

	var resumed *clientauth.Session
	if sess, err := store.Load(); err == nil && !sess.IsExpired(time.Now().UTC()) {
		resumed = &sess
	}

	serverURL := resolveServerURL(*serverFlag, os.Getenv("TERMIX_SERVER_URL"), resumed)
	if resumed != nil && resumed.ServerURL != "" && resumed.ServerURL != serverURL {
		// Force re-auth if user explicitly switched to a different server URL.
		resumed = nil
	}

	restClient, err := api.NewClient(serverURL)
	if err != nil {
		return err
	}

	model := tui.NewModel(tui.Config{
		REST:    restClient,
		Store:   store,
		Session: resumed,
	})

	prog := tea.NewProgram(model, tea.WithAltScreen())
	finalModel, err := prog.Run()
	if fm, ok := finalModel.(tui.Model); ok {
		fm.Close()
	}
	return err
}

func resolveServerURL(flagVal, envVal string, resumed *clientauth.Session) string {
	if v := strings.TrimSpace(flagVal); v != "" {
		return v
	}
	if v := strings.TrimSpace(envVal); v != "" {
		return v
	}
	if resumed != nil && strings.TrimSpace(resumed.ServerURL) != "" {
		return resumed.ServerURL
	}
	return defaultServerURL
}

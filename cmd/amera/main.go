// Command amera is both the memory server and its client; see the README.
package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/eltrovert/amera/internal/client"
	"github.com/eltrovert/amera/internal/importer"
	"github.com/eltrovert/amera/internal/scrub"
	"github.com/eltrovert/amera/internal/server"
	"github.com/eltrovert/amera/internal/store"
	"github.com/eltrovert/amera/internal/worker"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// version is the release this binary was built from, set with
// -ldflags "-X main.version=v1.2.3". A build without it reports "dev".
var version = "dev"

const usage = `usage: amera <command>

client: search, get, store, context, lessons, prompts, hook, mcp, flush, version
server: serve, token add|revoke|list, hide [--undo] <id>, oneoff <text>, retry-dead, import,
        lesson add|approve|retire|enforce, owner <git owner> <project glob>`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	command, args := os.Args[1], os.Args[2:]
	var err error
	switch command {
	case "serve":
		err = serve(ctx)
	case "token", "hide", "oneoff", "retry-dead", "lesson", "owner":
		err = admin(command, args)
	case "import":
		err = importer.Run(args, os.Stdout)
	case "search":
		err = search(ctx, args)
	case "get":
		err = get(ctx, args)
	case "store":
		err = remember(ctx, args)
	case "context":
		err = contextText(ctx, args)
	case "lessons":
		err = lessons(ctx, args)
	case "prompts":
		err = prompts(os.Stdout, args)
	case "hook":
		hook(ctx, args)
	case "mcp":
		var c *client.Client
		if c, err = client.New(); err == nil {
			err = c.Bridge(ctx, &mcp.StdioTransport{})
		}
	case "flush":
		err = flush(ctx)
	case "version", "--version", "-version":
		fmt.Println("amera", version)
	default:
		err = errors.New(usage)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "amera:", err)
		os.Exit(1)
	}
}

func openStore() (*store.Store, error) {
	return store.Open(cmp.Or(os.Getenv("AMERA_DB"), "amera.db"))
}

func serve(ctx context.Context) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	key := os.Getenv("AMERA_LLM_KEY")
	if file := os.Getenv("AMERA_LLM_KEY_FILE"); key == "" && file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("AMERA_LLM_KEY_FILE: %w", err)
		}
		key = strings.TrimSpace(string(data))
	}
	list := func(key string) []string {
		return strings.FieldsFunc(os.Getenv(key), func(r rune) bool { return r == ',' || r == ' ' })
	}
	areas := list("AMERA_WORK")

	st, err := openStore()
	if err != nil {
		return err
	}
	defer st.Close()
	st.Personal = list("AMERA_PERSONAL")
	listener, err := net.Listen("tcp", cmp.Or(os.Getenv("AMERA_LISTEN"), "127.0.0.1:8377"))
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           server.New(st, areas, log),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	w := &worker.Worker{
		Store: st, Key: key, Areas: areas, Log: log,
		URL:   cmp.Or(os.Getenv("AMERA_LLM_URL"), "https://generativelanguage.googleapis.com/v1beta/openai"),
		Model: cmp.Or(os.Getenv("AMERA_LLM_MODEL"), "gemini-4-hydrogen"),
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	defer func() { cancel(); <-done }()

	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(listener) }()
	log.Info("listening", "addr", listener.Addr().String())
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	return srv.Shutdown(shutdown)
}

func admin(command string, args []string) error {
	st, err := openStore()
	if err != nil {
		return err
	}
	defer st.Close()
	switch {
	case command == "retry-dead" && len(args) == 0:
		n, err := st.RetryDead()
		if err == nil {
			fmt.Printf("queued %d dead turns again\n", n)
		}
		return err
	case command == "oneoff" && len(args) == 1 && args[0] != "":
		n, err := st.MarkOneOff(args[0])
		if err == nil {
			fmt.Printf("flagged %d sessions as one-off\n", n)
		}
		return err
	case command == "lesson" && len(args) > 0:
		return lesson(st, args[0], args[1:])
	case command == "owner" && len(args) == 2 && args[0] != "" && args[1] != "":
		n, err := st.SetOwner(args[0], args[1])
		if err == nil {
			fmt.Printf("named the owner of %d memories\n", n)
		}
		return err
	case command == "hide":
		flags := flag.NewFlagSet("hide", flag.ExitOnError)
		undo := flags.Bool("undo", false, "show the memory again")
		_ = flags.Parse(args)
		id, err := strconv.ParseInt(flags.Arg(0), 10, 64)
		if err != nil || flags.NArg() != 1 {
			return errors.New("usage: amera hide [--undo] <id>")
		}
		return st.Hide(id, *undo)
	case command == "token" && len(args) == 2 && args[0] == "add":
		token, err := st.AddToken(args[1])
		if err == nil {
			fmt.Println(token)
		}
		return err
	case command == "token" && len(args) == 2 && args[0] == "revoke":
		return st.RevokeToken(args[1])
	case command == "token" && len(args) == 1 && args[0] == "list":
		tokens, err := st.Tokens()
		for _, t := range tokens {
			state := "created " + t.CreatedAt
			if t.RevokedAt != "" {
				state = "revoked " + t.RevokedAt
			}
			fmt.Printf("%s\t%s\n", t.Machine, state)
		}
		return err
	}
	return errors.New(usage)
}

const lessonUsage = `usage: amera lesson add [--scope S] [--project P] [--owner O] [--why W] [--quote Q] <rule>
       amera lesson approve [--scope project|company|everywhere] <id>
       amera lesson retire [--by <id>] <id>
       amera lesson enforce <id> <check>, or "" to show the lesson again`

// prompts prints what a person typed in Claude Code sessions, with secrets removed. It reads
// the transcripts on this machine and sends nothing, so a model may read its output.
func prompts(out io.Writer, args []string) error {
	flags := flag.NewFlagSet("prompts", flag.ExitOnError)
	home, _ := os.UserHomeDir()
	root := flags.String("from", filepath.Join(home, ".claude", "projects"), "folder of Claude Code sessions")
	project := flags.String("project", "", "only sessions of folders with this text in their name")
	since := flags.String("since", "", "only prompts from this date on, such as 2026-11-01")
	every := flags.Bool("all", false, "also prompts that a program sent")
	_ = flags.Parse(args)
	if *since == "" {
		return errors.New("usage: amera prompts --since 2026-11-01 [--project P] [--from DIR]")
	}
	return client.Prompts(*root, *project, *since, *every, out, os.Stderr)
}

// lesson runs on the server only, so that no agent with a token can widen or approve a lesson.
func lesson(st *store.Store, action string, args []string) error {
	flags := flag.NewFlagSet("lesson "+action, flag.ExitOnError)
	var l store.Lesson
	var by int64
	switch action {
	case "add":
		flags.StringVar(&l.Scope, "scope", "project", strings.Join(store.Scopes, ", "))
		flags.StringVar(&l.Project, "project", "", "git repository or folder name")
		flags.StringVar(&l.Owner, "owner", "", "git owner, which names the company")
		flags.StringVar(&l.Why, "why", "", "the reason")
		flags.StringVar(&l.Quote, "quote", "", "the words that taught it")
	case "approve":
		flags.StringVar(&l.Scope, "scope", "", strings.Join(store.Scopes, ", ")+"; keeps the current one when empty")
	case "retire":
		flags.Int64Var(&by, "by", 0, "the lesson that replaces it")
	}
	_ = flags.Parse(args)
	if action == "add" && flags.NArg() > 0 {
		l.Rule = strings.Join(flags.Args(), " ")
		id, err := st.AddLesson(l)
		if err == nil {
			fmt.Printf("added lesson %d\n", id)
		}
		return err
	}
	id, err := strconv.ParseInt(flags.Arg(0), 10, 64)
	switch {
	case err != nil:
	case action == "approve" && flags.NArg() == 1:
		return st.ApproveLesson(id, l.Scope)
	case action == "retire" && flags.NArg() == 1:
		return st.RetireLesson(id, by)
	case action == "enforce" && flags.NArg() == 2:
		return st.EnforceLesson(id, flags.Arg(1))
	}
	return errors.New(lessonUsage)
}

// afterSuccess sends what the offline queue holds, briefly: the caller is waiting.
func afterSuccess(ctx context.Context, c *client.Client) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, _, _ = c.Flush(ctx)
}

func read(ctx context.Context, path string) (*client.Client, []byte, error) {
	c, err := client.New()
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	data, err := c.Get(ctx, path)
	return c, data, err
}

func search(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("search", flag.ExitOnError)
	project := flags.String("project", "", "only this project")
	all := flags.Bool("all", false, "search every company, not only that of this folder and your personal projects")
	area := flags.String("area", "", "work, personal or unknown")
	limit := flags.Int("limit", 10, "at most 50")
	asJSON := flags.Bool("json", false, "print JSON")
	_ = flags.Parse(args)
	if flags.NArg() == 0 {
		return errors.New("usage: amera search [flags] <words>")
	}
	q := url.Values{"q": {strings.Join(flags.Args(), " ")}, "project": {*project}, "area": {*area}, "limit": {strconv.Itoa(*limit)}}
	if !*all {
		_, owner := client.Project("")
		q.Set("owner", owner)
	}
	c, data, err := read(ctx, client.MemoriesPath+"?"+q.Encode())
	if err != nil {
		return err
	}
	var out struct{ Results []store.Memory }
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	if len(out.Results) == 0 && !*all {
		fmt.Fprintln(os.Stderr, "amera: nothing found for this company; --all searches every company")
	}
	if *asJSON {
		os.Stdout.Write(data)
	} else {
		for _, m := range out.Results {
			fmt.Printf("#%d %s [%s] %s: %s\n    %s\n", m.ID, store.Clip(m.CreatedAt, 10), m.Type, m.Project, m.Title,
				store.Clip(strings.Join(strings.Fields(m.Narrative), " "), 200))
		}
	}
	afterSuccess(ctx, c)
	return nil
}

func get(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: amera get <id>")
	}
	if _, err := strconv.ParseInt(args[0], 10, 64); err != nil {
		return errors.New("id must be a number")
	}
	c, data, err := read(ctx, client.MemoriesPath+"/"+args[0])
	if err != nil {
		return err
	}
	var m store.Memory
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	fmt.Printf("#%d [%s] %s\n", m.ID, m.Type, m.Title)
	fmt.Printf("%s | %s (%s) | %s on %s\n", m.CreatedAt, m.Project, m.Area, m.Harness, m.Machine)
	if m.Subtitle != "" {
		fmt.Println(m.Subtitle)
	}
	fmt.Printf("\n%s\n", m.Narrative)
	for _, f := range m.Facts {
		fmt.Println("- " + f)
	}
	for _, list := range []struct {
		name  string
		items []string
	}{{"concepts", m.Concepts}, {"read", m.FilesRead}, {"modified", m.FilesModified}} {
		if len(list.items) > 0 {
			fmt.Printf("%s: %s\n", list.name, strings.Join(list.items, ", "))
		}
	}
	afterSuccess(ctx, c)
	return nil
}

func contextText(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("context", flag.ExitOnError)
	project := flags.String("project", "", "defaults to the project of this folder")
	taught := flags.Bool("lessons", false, "show lessons too; they always come without a query")
	_ = flags.Parse(args)
	here, owner := client.Project("")
	q := url.Values{"project": {cmp.Or(*project, here)}, "q": {strings.Join(flags.Args(), " ")}}
	// The owner of this folder says nothing about another project.
	if *project == "" || *project == here {
		q.Set("owner", owner)
	}
	if *taught || flags.NArg() == 0 {
		q.Set("lessons", "1")
	}
	c, data, err := read(ctx, "/v1/context?"+q.Encode())
	if err != nil {
		return err
	}
	if len(data) > 0 {
		fmt.Println(strings.TrimRight(string(data), "\n"))
	}
	afterSuccess(ctx, c)
	return nil
}

func lessons(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("lessons", flag.ExitOnError)
	all := flags.Bool("all", false, "every lesson, not only those that could apply in this folder")
	asJSON := flags.Bool("json", false, "print JSON")
	_ = flags.Parse(args)
	q := url.Values{}
	if !*all {
		project, owner := client.Project("")
		q = url.Values{"project": {project}, "owner": {owner}}
	}
	c, data, err := read(ctx, "/v1/lessons?"+q.Encode())
	if err != nil {
		return err
	}
	if *asJSON {
		os.Stdout.Write(data)
	} else {
		var out struct{ Lessons []store.Lesson }
		if err := json.Unmarshal(data, &out); err != nil {
			return err
		}
		for _, l := range out.Lessons {
			where := map[string]string{"project": strings.TrimLeft(l.Owner+"/"+l.Project, "/"), "company": l.Owner, "everywhere": "everywhere"}[l.Scope]
			fmt.Printf("#%d [%s] %s\n    applies to: %s | seen: %d sessions, last %s\n", l.ID, l.Status, l.Rule, where, l.Sessions, store.Clip(l.LastSeen, 10))
			if l.Quote != "" {
				fmt.Printf("    your words: %q\n", l.Quote)
			}
			if l.EnforcedBy != "" {
				fmt.Println("    checked by: " + l.EnforcedBy)
			}
			if l.ReplacedBy != 0 {
				fmt.Printf("    replaced by: #%d\n", l.ReplacedBy)
			}
		}
	}
	afterSuccess(ctx, c)
	return nil
}

// send delivers a write or saves it. Being offline or unconfigured is not a failure.
func send(ctx context.Context, path string, v any) ([]byte, error) {
	c, err := client.New()
	if c == nil {
		return nil, err
	}
	body, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	reply, deferred, err := c.Send(ctx, path, body)
	if err != nil {
		return nil, err
	}
	if deferred != nil {
		fmt.Fprintln(os.Stderr, "amera: saved to send later:", deferred)
	}
	return reply, nil
}

func remember(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("store", flag.ExitOnError)
	project := flags.String("project", "", "defaults to the project of this folder")
	kind := flags.String("type", "", strings.Join(store.Types, ", "))
	title := flags.String("title", "", "defaults to the first line")
	replaces := flags.Int64("replaces", 0, "id of the memory of the same project that this makes outdated")
	_ = flags.Parse(args)
	text := strings.Join(flags.Args(), " ")
	if text == "-" {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		if err != nil {
			return err
		}
		text = string(data)
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("usage: amera store [flags] <text>, or - to read stdin")
	}
	// Refused here, because offline the server's refusal would only show up later.
	if *kind != "" && !slices.Contains(store.Types, *kind) {
		return errors.New("type must be one of " + strings.Join(store.Types, ", "))
	}
	here, owner := client.Project("")
	if *project != "" && *project != here {
		owner = ""
	}
	// Scrubbed here too: the offline queue is on disk.
	reply, err := send(ctx, client.MemoriesPath, map[string]any{
		"uid": rand.Text(), "harness": "cli", "project": cmp.Or(*project, here), "owner": owner,
		"type": *kind, "title": scrub.Text(*title), "narrative": scrub.Text(text), "replaces": *replaces,
	})
	if err != nil || reply == nil {
		return err
	}
	var out struct {
		ID      int64
		Created bool
	}
	if err := json.Unmarshal(reply, &out); err != nil {
		return err
	}
	if out.Created {
		fmt.Printf("stored #%d\n", out.ID)
	} else {
		fmt.Printf("already stored as #%d\n", out.ID)
	}
	return nil
}

// hook never fails the tool that called it and never writes to its stdout.
func hook(ctx context.Context, args []string) {
	defer func() {
		if p := recover(); p != nil {
			fmt.Fprintln(os.Stderr, "amera hook:", p)
		}
	}()
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "amera hook: name claude-code, codex or json")
		return
	}
	turn, err := client.Turn(args[0], args[1:], os.Stdin)
	if err == nil && turn != nil {
		_, err = send(ctx, client.TurnsPath, turn)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "amera hook:", err)
	}
}

func flush(ctx context.Context) error {
	c, err := client.New()
	if err != nil {
		return err
	}
	sent, refused, err := c.Flush(ctx)
	fmt.Printf("sent %d, rejected %d\n", sent, refused)
	return err
}

package client_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/eltrovert/amera/internal/client"
	"github.com/eltrovert/amera/internal/server"
	"github.com/eltrovert/amera/internal/store"
)

func setup(t *testing.T, url, token string) (*client.Client, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AMERA_URL", url)
	t.Setenv("AMERA_TOKEN", token)
	t.Setenv("AMERA_TOKEN_FILE", "")
	c, err := client.New()
	if err != nil {
		t.Fatal(err)
	}
	return c, filepath.Join(home, ".local", "state", "amera", "queue")
}

func files(dir string) []string {
	names, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	return names
}

func TestOfflineQueue(t *testing.T) {
	ctx := context.Background()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	free.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "amera.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	token, _ := st.AddToken("laptop")
	c, queue := setup(t, "http://"+addr, token)

	for _, text := range []string{"first", "second", "third"} {
		reply, deferred, err := c.Send(ctx, client.MemoriesPath, []byte(`{"narrative":"`+text+`"}`))
		if reply != nil || deferred == nil || err != nil {
			t.Fatal(string(reply), deferred, err)
		}
	}
	if len(files(queue)) != 3 {
		t.Fatal(files(queue))
	}
	if info, _ := os.Stat(queue); info.Mode().Perm() != 0o700 {
		t.Error("queue dir", info.Mode())
	}
	if info, _ := os.Stat(files(queue)[0]); info.Mode().Perm() != 0o600 {
		t.Error("queue file", info.Mode())
	}
	if sent, _, err := c.Flush(ctx); sent != 0 || err == nil {
		t.Fatal("flushed without a server", sent, err)
	}

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skip("port taken:", err)
	}
	srv := httptest.NewUnstartedServer(server.New(st, nil, slog.New(slog.DiscardHandler)))
	srv.Listener.Close()
	srv.Listener = listener
	srv.Start()
	t.Cleanup(srv.Close)

	// A lost reply leaves the file behind, so the same write arrives twice.
	data, _ := os.ReadFile(files(queue)[0])
	if sent, _, err := c.Flush(ctx); sent != 3 || err != nil {
		t.Fatal(sent, err)
	}
	os.WriteFile(filepath.Join(queue, "0.json"), data, 0o600)
	if _, _, err := c.Send(ctx, client.MemoriesPath, []byte(`{"narrative":"fourth"}`)); err != nil {
		t.Fatal(err)
	}
	got, _ := st.Search(store.Query{})
	var order []string
	for _, m := range slices.Backward(got) {
		order = append(order, m.Narrative)
	}
	if strings.Join(order, " ") != "first second third fourth" || len(files(queue)) != 0 {
		t.Errorf("stored %q, left %v", order, files(queue))
	}
}

func TestRejectedDoesNotBlockUnauthorizedKeeps(t *testing.T) {
	status := http.StatusUnauthorized
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if status != 200 {
			w.WriteHeader(status)
			return
		}
		if strings.Contains(string(body), "bad") {
			w.WriteHeader(400)
			return
		}
		io.WriteString(w, `{"queued":true}`)
	}))
	defer srv.Close()
	c, queue := setup(t, srv.URL, "tok")
	ctx := context.Background()
	for _, body := range []string{`{"v":"bad"}`, `{"v":"good"}`} {
		if _, deferred, err := c.Send(ctx, client.TurnsPath, []byte(body)); deferred == nil || err != nil {
			t.Fatal(deferred, err)
		}
	}
	c.Flush(ctx)
	if len(files(queue)) != 2 {
		t.Fatal("401 must keep the files", files(queue))
	}
	status = 200
	sent, refused, err := c.Flush(ctx)
	if sent != 1 || refused != 1 || err != nil || len(files(queue)) != 0 || len(files(filepath.Join(queue, "rejected"))) != 1 {
		t.Error(sent, refused, err, files(queue))
	}
}

func TestOfflineQueueIsBounded(t *testing.T) {
	// A server that is never reachable, so every write is kept.
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	free.Close()
	c, queue := setup(t, "http://"+addr, "tok")
	ctx := context.Background()
	for range client.QueueMax + 3 {
		if _, deferred, err := c.Send(ctx, client.MemoriesPath, []byte(`{"narrative":"x"}`)); err != nil || deferred == nil {
			t.Fatal(deferred, err)
		}
	}
	names := files(queue)
	if len(names) != client.QueueMax {
		t.Errorf("kept %d writes, want %d", len(names), client.QueueMax)
	}
}

func TestTokenStaysWithItsServer(t *testing.T) {
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = r.Header.Get("Authorization") }))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer srv.Close()
	c, queue := setup(t, srv.URL, "tok")
	c.Get(context.Background(), "/v1/memories")
	c.Send(context.Background(), client.TurnsPath, []byte(`{}`))
	if leaked != "" || len(files(queue)) != 1 {
		t.Errorf("leaked %q, queued %d", leaked, len(files(queue)))
	}
}

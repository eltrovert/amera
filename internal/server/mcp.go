package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/eltrovert/amera/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type searchArgs struct {
	Query   string `json:"query" jsonschema:"words to look for: names, error messages, file paths, topics"`
	Project string `json:"project,omitempty" jsonschema:"git repository or folder name; omit to search every project of the company"`
	Owner   string `json:"owner,omitempty" jsonschema:"git owner of the repository you work in, from its origin URL; names the company to search"`
	All     bool   `json:"all_companies,omitempty" jsonschema:"search every company; only when the user asks for it"`
	Area    string `json:"area,omitempty" jsonschema:"work, personal or unknown"`
	Type    string `json:"type,omitempty" jsonschema:"bugfix, change, decision, discovery, feature, refactor or review"`
	Limit   int    `json:"limit,omitempty" jsonschema:"default 10, at most 50"`
}

type hit struct {
	ID        int64  `json:"id"`
	Project   string `json:"project"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	Snippet   string `json:"snippet"`
	CreatedAt string `json:"created_at"`
}

type hits struct {
	Results []hit `json:"results"`
}

type getArgs struct {
	IDs []int64 `json:"ids" jsonschema:"memory ids, at most 20"`
}

type timelineArgs struct {
	ID     int64 `json:"id" jsonschema:"memory id to look around"`
	Before *int  `json:"before,omitempty" jsonschema:"older memories to include, default 3, at most 20"`
	After  *int  `json:"after,omitempty" jsonschema:"newer memories to include, default 3, at most 20"`
}

type full struct {
	Memories []store.Memory `json:"memories"`
}

type storeArgs struct {
	Text    string   `json:"text" jsonschema:"what was learned or decided and why, readable on its own. Never include secrets."`
	Title   string   `json:"title,omitempty" jsonschema:"one line stating the finding; defaults to the first line of text"`
	Type    string   `json:"type,omitempty" jsonschema:"bugfix, change, decision, discovery (default), feature, refactor or review"`
	Project string   `json:"project,omitempty" jsonschema:"git repository or folder name this is about"`
	Owner   string   `json:"owner,omitempty" jsonschema:"git owner of the repository"`
	Facts   []string `json:"facts,omitempty" jsonschema:"concrete names, values, paths, versions or commands"`
	// Within one project only, and the old memory can be restored.
	Replaces int64 `json:"replaces,omitempty" jsonschema:"id of the one memory of the same project that this makes outdated"`
}

func hitsOf(found []store.Memory) []hit {
	out := []hit{}
	for _, m := range found {
		out = append(out, hit{m.ID, m.Project, m.Type, m.Title, store.Clip(m.Narrative, 200), m.CreatedAt})
	}
	return out
}

func (s *server) mcpHandler() http.Handler {
	cache := mcp.NewSchemaCache()
	return mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return s.mcpServer(r.Context().Value(machineKey{}).(string), cache)
	}, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// The server is reached through a Tailscale hostname proxied to localhost, which this check
		// rejects. The bearer token already stops a rebinding page from calling it.
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        maxBody,
	})
}

// A server per request is what binds the tools to the caller's machine.
func (s *server) mcpServer(machine string, cache *mcp.SchemaCache) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "amera", Version: "1"}, &mcp.ServerOptions{
		SchemaCache:  cache,
		Instructions: "Memory shared by all of the owner's machines and coding tools. Search it before investigating something that may have been solved before; store durable findings. Never store secrets.",
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "memory_search",
		Description: "Search memories of earlier coding sessions. Use before investigating a bug, making a design decision, " +
			"or when the user refers to past work. Returns ids and snippets; call memory_get for the full text. " +
			"Finds memories of the company named by owner, personal ones and those without an owner.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in searchArgs) (*mcp.CallToolResult, hits, error) {
		if strings.TrimSpace(in.Query) == "" {
			return nil, hits{}, errors.New("query is required")
		}
		found, err := s.store.Search(store.Query{Text: in.Query, Project: in.Project, Area: in.Area, Type: in.Type, Limit: in.Limit, Owner: in.Owner, OneCompany: !in.All})
		return nil, hits{hitsOf(found)}, s.toolError(err)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "memory_get",
		Description: "Read memories in full by id. Use after memory_search or memory_timeline when a snippet is relevant.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in getArgs) (*mcp.CallToolResult, full, error) {
		if len(in.IDs) > 20 {
			return nil, full{}, errors.New("at most 20 ids")
		}
		found, err := s.store.Get(in.IDs...)
		return nil, full{found}, s.toolError(err)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "memory_timeline",
		Description: "List the memories recorded just before and after one memory in the same project. Use to understand what led to a finding and what followed.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in timelineArgs) (*mcp.CallToolResult, hits, error) {
		before, after := 3, 3
		if in.Before != nil {
			before = *in.Before
		}
		if in.After != nil {
			after = *in.After
		}
		found, err := s.store.Timeline(in.ID, before, after)
		return nil, hits{hitsOf(found)}, s.toolError(err)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "memory_store",
		Description: "Save one durable memory for future sessions. Use for a decision and its reason, a root cause, a gotcha, " +
			"or when the user asks you to remember something. Set replaces when it corrects a memory that is now wrong. Never store secrets, tokens, API keys, passwords or credentials.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in storeArgs) (*mcp.CallToolResult, stored, error) {
		out, err := s.remember(machine, "mcp", remember{
			Project: in.Project, Owner: in.Owner, Type: in.Type, Title: in.Title, Narrative: in.Text, Facts: in.Facts, Replaces: in.Replaces,
		})
		return nil, out, s.toolError(err)
	})
	return srv
}

// toolError keeps internal details out of what the model sees.
func (s *server) toolError(err error) error {
	if err == nil || callerFault(err) || errors.Is(err, store.ErrNotFound) {
		return err
	}
	s.log.Error("tool failed", "err", err)
	return errors.New("internal error")
}

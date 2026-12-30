package client

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Bridge serves the remote server's MCP tools on local, usually stdio.
func (c *Client) Bridge(ctx context.Context, local mcp.Transport) error {
	if c.config != nil {
		return c.config
	}
	impl := &mcp.Implementation{Name: "amera", Version: "1"}
	remote, err := mcp.NewClient(impl, nil).Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             c.url + "/mcp",
		HTTPClient:           c.http,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if err != nil {
		return err
	}
	defer remote.Close()
	tools, err := remote.ListTools(ctx, nil)
	if err != nil {
		return err
	}
	var instructions string
	if info := remote.InitializeResult(); info != nil {
		instructions = info.Instructions
	}
	srv := mcp.NewServer(impl, &mcp.ServerOptions{Instructions: instructions})
	for _, tool := range tools.Tools {
		srv.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return remote.CallTool(ctx, &mcp.CallToolParams{Name: req.Params.Name, Arguments: req.Params.Arguments})
		})
	}
	return srv.Run(ctx, local)
}

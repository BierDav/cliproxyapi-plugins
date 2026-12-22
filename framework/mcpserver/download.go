package mcpserver

import "github.com/modelcontextprotocol/go-sdk/mcp"

// DownloadURL stands for the download URL in a tool result: the host's MCP
// gateway replaces it, wherever it appears, with a URL on the gateway that
// streams the file given to AttachDownload.
const DownloadURL = "cliproxy-download-url"

// downloadMetaKey is where the gateway looks for the file's source. It removes
// the entry before the result reaches the agent.
const downloadMetaKey = "cliproxy/download"

// Download says where a file is. The gateway fetches it from there each time
// an agent uses the download URL, and stores nothing.
type Download struct {
	URL string `json:"url"`
	// Headers go to the source with the request. The agent never sees them.
	Headers   map[string]string `json:"headers,omitempty"`
	Filename  string            `json:"filename,omitempty"`
	MediaType string            `json:"media_type,omitempty"`
}

// AttachDownload makes the gateway offer d for download. The result has to
// contain DownloadURL, or the agent never learns the URL. It needs a host
// whose docs/mcp-gateway.md describes "File downloads".
func AttachDownload(result *mcp.CallToolResult, d Download) {
	if result.Meta == nil {
		result.Meta = mcp.Meta{}
	}
	result.Meta[downloadMetaKey] = d
}

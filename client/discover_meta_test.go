package client

import (
	"testing"

	"github.com/finemcp/finemcp"
)

func TestApplyDiscover_ServerInfoFromMeta(t *testing.T) {
	c := &Client{}
	d := &finemcp.DiscoverResult{
		Meta: map[string]any{finemcp.MetaKeyServerInfo: map[string]any{"name": "other-sdk", "version": "9"}},
	}
	c.applyDiscover(d)
	if d.ServerInfo.Name != "other-sdk" || d.ServerInfo.Version != "9" || c.serverInfo.Name != "other-sdk" {
		t.Fatalf("serverInfo not taken from _meta: %+v / %+v", d.ServerInfo, c.serverInfo)
	}
}

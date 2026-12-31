package webdav

import (
	"context"
	"path"
	"sync"

	"github.com/rclone/rclone/vfs"
)

type propfindNodesKey struct{}

// x/net/webdav opens each listed child repeatedly to collect properties.
// Reuse the nodes enumerated by this request, not the global directory cache:
// a new request must still refresh metadata when DirCacheTime is zero.
type propfindNodes struct {
	mu    sync.Mutex
	nodes map[string]vfs.Node
}

func propfindNode(ctx context.Context, name string) vfs.Node {
	if cache, ok := ctx.Value(propfindNodesKey{}).(*propfindNodes); ok {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		return cache.nodes[path.Clean("/"+name)]
	}
	return nil
}

func rememberPropfindNode(ctx context.Context, name string, node vfs.Node) {
	if cache, ok := ctx.Value(propfindNodesKey{}).(*propfindNodes); ok {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		// A Depth: infinity traversal can cover the entire remote.
		if len(cache.nodes) < 100_000 {
			cache.nodes[path.Clean("/"+name)] = node
		}
	}
}

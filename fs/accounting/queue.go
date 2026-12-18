package accounting

import (
	"context"
	"maps"
	"slices"

	"github.com/rclone/rclone/fs/rc"
)

// QueuedTransfer describes a file waiting to be transferred
type QueuedTransfer struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Group string `json:"group"`
	SrcFs string `json:"srcFs"`
	DstFs string `json:"dstFs"`
}

// QueueFunc returns the files currently waiting in a transfer queue.
//
// The Group field of the results is ignored.
type QueueFunc func() []QueuedTransfer

// AddQueue registers a transfer queue with the stats so that its
// contents are returned by core/queued.
//
// Call remove when the queue is finished with.
func (s *StatsInfo) AddQueue(queue QueueFunc) (remove func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queues == nil {
		s.queues = make(map[int]QueueFunc)
	}
	id := s.nextQueueID
	s.nextQueueID++
	s.queues[id] = queue
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.queues, id)
	}
}

// queued returns the files waiting in all the registered queues
func (s *StatsInfo) queued(group string) (out []QueuedTransfer) {
	s.mu.RLock()
	var queues []QueueFunc
	for _, id := range slices.Sorted(maps.Keys(s.queues)) {
		queues = append(queues, s.queues[id])
	}
	s.mu.RUnlock()
	// The queues must be read without s.mu held as they update the
	// stats while holding their own locks
	for _, queue := range queues {
		for _, item := range queue() {
			item.Group = group
			out = append(out, item)
		}
	}
	return out
}

func rcQueued(ctx context.Context, in rc.Params) (rc.Params, error) {
	// Check to see if we should filter by group.
	group, err := in.GetString("group")
	if rc.NotErrParamNotFound(err) {
		return rc.Params{}, err
	}

	var names []string
	if group != "" {
		names = []string{group}
	} else {
		names = append([]string{globalStats}, groups.names()...)
	}

	queued := []QueuedTransfer{}
	for _, name := range names {
		if stats := groups.get(name); stats != nil {
			queued = append(queued, stats.queued(name)...)
		}
	}

	return rc.Params{"queued": queued}, nil
}

func init() {
	rc.Add(rc.Call{
		Path:  "core/queued",
		Fn:    rcQueued,
		Title: "Returns the files waiting to be transferred.",
		Help: `
This returns the files which a running sync, copy or move has queued for
transfer but not yet started transferring:

	rclone rc core/queued

Files still waiting to be checked are not included, and files may be
added to the queue as long as checking continues. The size of the queue
is limited by ` + "`--max-backlog`" + `.

Parameters

- group - name of the stats group (string, optional)

If group is not provided then the queued files for all groups will be
returned.

Returns the following values:
` + "```" + `
{
	"queued":  an array of files waiting to be transferred, in no particular order:
		[
			{
				"name": name of the file relative to the root of the sync, copy or move,
				"size": size of the file in bytes, -1 if unknown,
				"group": stats group of the operation,
				"srcFs": source remote of the operation,
				"dstFs": destination remote of the operation
			}
		]
}
` + "```" + `
`,
	})
}

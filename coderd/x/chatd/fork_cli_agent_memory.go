package chatd

import (
	"sync"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

const (
	// forkCLIAgentMemoryAgents bounds the agent runs whose unbridged
	// answer the server remembers.
	forkCLIAgentMemoryAgents = 1024
	// forkCLIAgentMemoryNotes bounds the chat and agent run pairs whose
	// shown job notes the server remembers.
	forkCLIAgentMemoryNotes = 4096
)

// forkCLIAgentKey names one run of a workspace agent: a restart or an
// update of the agent makes a new key, so its answers are asked again.
type forkCLIAgentKey struct {
	agent     uuid.UUID
	startedAt int64
	version   string
}

// forkCLIAgentKeyOf returns the key of the run that row describes, and
// false when row does not say which run it is.
func forkCLIAgentKeyOf(row database.WorkspaceAgent) (forkCLIAgentKey, bool) {
	if row.ID == uuid.Nil || !row.StartedAt.Valid {
		return forkCLIAgentKey{}, false
	}
	return forkCLIAgentKey{agent: row.ID, startedAt: row.StartedAt.Time.UnixNano(), version: row.Version}, true
}

// forkCLINoteKey names the job notes one chat saw on one agent run.
type forkCLINoteKey struct {
	chat  uuid.UUID
	agent forkCLIAgentKey
}

// forkCLIAgentMemory is what the server knows about agent runs across the
// steps of every chat. It holds only definite answers: why an agent run
// cannot bridge, and the job notes a chat already saw on it. Each map
// drops its oldest entry when full, so the memory stays bounded without a
// timer. The zero value is ready to use.
type forkCLIAgentMemory struct {
	mu        sync.Mutex
	unbridged forkCLICappedMap[forkCLIAgentKey, forkCLIUnbridged]
	noted     forkCLICappedMap[forkCLINoteKey, forkCLIJobNote]
}

func (m *forkCLIAgentMemory) unbridgedOn(key forkCLIAgentKey) (forkCLIUnbridged, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.unbridged.get(key)
}

func (m *forkCLIAgentMemory) rememberUnbridged(key forkCLIAgentKey, u forkCLIUnbridged) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unbridged.put(key, u, forkCLIAgentMemoryAgents)
}

// firstNote reports whether chat saw note n on the agent run yet, and
// records that it did.
func (m *forkCLIAgentMemory) firstNote(key forkCLINoteKey, n forkCLIJobNote) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	noted, _ := m.noted.get(key)
	if noted&n != 0 {
		return false
	}
	m.noted.put(key, noted|n, forkCLIAgentMemoryNotes)
	return true
}

// forkCLICappedMap is a map that drops its oldest key when a new key
// would grow it past its bound. It is not safe for concurrent use.
type forkCLICappedMap[K comparable, V any] struct {
	m     map[K]V
	order []K
}

func (c *forkCLICappedMap[K, V]) get(k K) (V, bool) {
	v, ok := c.m[k]
	return v, ok
}

// put sets k to v. A new key past max drops the oldest key first.
func (c *forkCLICappedMap[K, V]) put(k K, v V, maxKeys int) {
	if c.m == nil {
		c.m = make(map[K]V)
	}
	if _, ok := c.m[k]; !ok {
		for len(c.order) >= maxKeys {
			delete(c.m, c.order[0])
			c.order = c.order[1:]
		}
		c.order = append(c.order, k)
	}
	c.m[k] = v
}

// forkCLIAgentFacts is what one bash call reads and records about its
// agent. With a key, the unbridged answer and the shown notes live in the
// server's memory, so later steps and chats skip them. Without one they
// live in the step, on the connection. The start level always lives in
// the step: a later step asks again.
type forkCLIAgentFacts struct {
	step   *forkCLIScriptRuntime
	memory *forkCLIAgentMemory
	conn   workspacesdk.AgentConn
	chat   uuid.UUID
	key    forkCLIAgentKey
	keyed  bool
}

func newForkCLIAgentFacts(step *forkCLIScriptRuntime, memory *forkCLIAgentMemory, binding workspaceBinding, chat uuid.UUID) forkCLIAgentFacts {
	facts := forkCLIAgentFacts{step: step, memory: memory, conn: binding.conn, chat: chat}
	if memory != nil {
		facts.key, facts.keyed = forkCLIAgentKeyOf(binding.agent)
	}
	return facts
}

func (f forkCLIAgentFacts) unbridged() (forkCLIUnbridged, bool) {
	if f.keyed {
		if u, ok := f.memory.unbridgedOn(f.key); ok {
			return u, true
		}
	}
	return f.step.unbridgedOn(f.conn)
}

func (f forkCLIAgentFacts) rememberUnbridged(u forkCLIUnbridged) {
	f.step.rememberUnbridged(f.conn, u)
	if f.keyed {
		f.memory.rememberUnbridged(f.key, u)
	}
}

func (f forkCLIAgentFacts) level() forkCLIStartLevel {
	return f.step.levelOn(f.conn)
}

func (f forkCLIAgentFacts) rememberLevel(l forkCLIStartLevel) {
	f.step.rememberLevel(f.conn, l)
}

func (f forkCLIAgentFacts) firstNote(n forkCLIJobNote) bool {
	if f.keyed {
		return f.memory.firstNote(forkCLINoteKey{chat: f.chat, agent: f.key}, n)
	}
	return f.step.firstNote(f.conn, n)
}

// forkWithFreshAgent returns b with the agent row a status check just
// read, so the key of the agent run follows a restart that kept the
// connection. A failed read or a row of another agent leaves b as it is.
func (b workspaceBinding) forkWithFreshAgent(fresh database.WorkspaceAgent, err error) workspaceBinding {
	if err == nil && fresh.ID == b.agent.ID {
		b.agent = fresh
	}
	return b
}

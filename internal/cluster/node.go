package cluster

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/hyp3rd/ewrap"
)

// NodeState represents membership state of a node.
type NodeState int

// Node state enumeration.
const (
	NodeAlive NodeState = iota
	NodeSuspect
	NodeDead
	// NodeLeft is a member that announced its own departure: it was
	// decommissioned and handed its data over. Like a dead member it owns
	// no keys and its record is kept for a while; unlike a death, which
	// other members conclude from silence and may get wrong, a departure
	// is the member's own word and is taken as said.
	NodeLeft
)

// internal constants.
const (
	nodeIDBytes = 8
)

func (s NodeState) String() string {
	switch s {
	case NodeAlive:
		return "alive"
	case NodeSuspect:
		return "suspect"
	case NodeDead:
		return "dead"
	case NodeLeft:
		return "left"
	default: // explicit default for revive enforce-switch-style
		return "unknown"
	}
}

// OnRing reports whether a member in this state owns keys. Suspect
// members stay on the ring: a suspicion is cheap to raise and cheap to
// refute, and moving data on every one would cost far more than routing
// around a slow node for a moment.
func (s NodeState) OnRing() bool { return s == NodeAlive || s == NodeSuspect }

// Gone reports whether a member in this state is out of the cluster,
// dead or departed, with only its record kept.
func (s NodeState) Gone() bool { return s == NodeDead || s == NodeLeft }

// NodeID is a stable identifier for a node.
type NodeID string

// Node is what a member of the cluster knows about one node.
type Node struct {
	ID      NodeID
	Address string // host:port for intra-cluster RPC
	// APIURL is the base URL of the node's client-facing API, when the
	// node advertises one. It travels with gossip so any node can tell a
	// client where the others are.
	APIURL string
	State  NodeState
	// Incarnation orders claims about the node. Only the node itself
	// raises it, to override a suspicion or a death notice about itself;
	// everybody else repeats the value they last heard.
	Incarnation uint64
	// LastSeen is the last time the node gave evidence of being alive: a
	// probe it answered, or a newer alive claim it issued.
	LastSeen time.Time
	// StateSince is when the node entered its current State.
	StateSince time.Time
}

// ErrInvalidAddress is returned when the node address is invalid.
var ErrInvalidAddress = ewrap.New("invalid node address")

// NewNode creates a node from address (host:port). If id empty, derive a short hex id using xxhash64.
func NewNode(id, addr string) *Node {
	if id == "" {
		hv := xxhash.Sum64String(addr)

		b := make([]byte, nodeIDBytes)
		binary.LittleEndian.PutUint64(b, hv)

		id = hex.EncodeToString(b)
	}

	now := time.Now()

	return &Node{ID: NodeID(id), Address: addr, State: NodeAlive, Incarnation: 1, LastSeen: now, StateSince: now}
}

// Validate basic fields.
func (n *Node) Validate() error {
	if n.Address == "" {
		return ErrInvalidAddress
	}

	_, _, err := net.SplitHostPort(n.Address)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidAddress, err)
	}

	return nil
}

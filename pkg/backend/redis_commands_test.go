package backend

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"
)

// Names of the commands the backends send, as go-redis reports them.
const (
	cmdGet      = "get"
	cmdSet      = "set"
	cmdDelete   = "del"
	cmdMultiGet = "mget"
	cmdScan     = "scan"
	cmdMulti    = "multi"
	cmdExec     = "exec"
)

// redisCall is one command as a client was asked to send it.
type redisCall struct {
	name string
	args []string
}

// redisTrip is one exchange with a server: a single command, a pipeline or
// a transaction.
type redisTrip struct {
	calls       []redisCall
	transaction bool
}

// commandLog is a go-redis hook that records every exchange.
type commandLog struct {
	mu    sync.Mutex
	trips []redisTrip
}

func (*commandLog) DialHook(next redis.DialHook) redis.DialHook { return next }

func (l *commandLog) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		l.record(cmd)

		return next(ctx, cmd)
	}
}

func (l *commandLog) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		l.record(cmds...)

		return next(ctx, cmds)
	}
}

func (l *commandLog) record(cmds ...redis.Cmder) {
	trip := redisTrip{calls: make([]redisCall, 0, len(cmds))}

	for _, cmd := range cmds {
		trip.calls = append(trip.calls, newRedisCall(cmd))
	}

	trip.transaction = trip.calls[0].name == cmdMulti

	// Connection setup is the client's business, not the backend's: it
	// happens whenever the pool opens a connection.
	if isConnectionSetup(trip) {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.trips = append(l.trips, trip)
}

func newRedisCall(cmd redis.Cmder) redisCall {
	words := make([]string, 0, len(cmd.Args()))

	for _, arg := range cmd.Args() {
		raw, isBytes := arg.([]byte)
		if isBytes {
			words = append(words, string(raw))

			continue
		}

		words = append(words, fmt.Sprint(arg))
	}

	return redisCall{name: strings.ToLower(words[0]), args: words[1:]}
}

func isConnectionSetup(trip redisTrip) bool {
	for _, call := range trip.calls {
		switch call.name {
		case "hello", "auth", "client", "select", "readonly", "cluster":
		default:
			return false
		}
	}

	return true
}

func (l *commandLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.trips = nil
}

func (l *commandLog) snapshot() []redisTrip {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.trips)
}

// commandNames returns the name of every command in the log, in order.
func (l *commandLog) commandNames() []string {
	var names []string

	for _, trip := range l.snapshot() {
		for _, call := range trip.calls {
			names = append(names, call.name)
		}
	}

	return names
}

// count returns how many commands of the given name are in the log.
func (l *commandLog) count(name string) int {
	total := 0

	for _, sent := range l.commandNames() {
		if sent == name {
			total++
		}
	}

	return total
}

// crc16 is the checksum Redis Cluster derives hash slots from: CRC-16 with
// the polynomial 0x1021, starting from zero.
func crc16(data string) uint16 {
	const (
		polynomial = 0x1021
		topBit     = 0x8000
		byteBits   = 8
	)

	var crc uint16

	for i := range len(data) {
		crc ^= uint16(data[i]) << byteBits

		for range byteBits {
			if crc&topBit != 0 {
				crc = crc<<1 ^ polynomial
			} else {
				crc <<= 1
			}
		}
	}

	return crc
}

// keySlot returns the hash slot of a key as Redis Cluster computes it:
// from the first non-empty "{...}" section when there is one, from the
// whole key otherwise.
func keySlot(key string) int {
	_, afterOpen, hasOpen := strings.Cut(key, "{")
	if hasOpen {
		tag, _, hasClose := strings.Cut(afterOpen, "}")
		if hasClose && tag != "" {
			key = tag
		}
	}

	return int(crc16(key) % redisSlots)
}

// fakeOwner returns which master of the cluster double serves a key.
func fakeOwner(name string) int {
	return min(keySlot(name)/(redisSlots/fakeMasters), fakeMasters-1)
}

// commandKeys returns the keys a command addresses. The second result is
// false for a command the backends have no reason to send.
func commandKeys(call redisCall) ([]string, bool) {
	switch call.name {
	case cmdGet, cmdSet:
		return call.args[:1], true
	case cmdDelete, cmdMultiGet:
		return call.args, true
	case cmdScan, cmdMulti, cmdExec:
		return nil, true
	default:
		return nil, false
	}
}

// slotsOf returns how many hash slots the keys of the given commands
// cover together.
func slotsOf(calls []redisCall) int {
	slots := map[int]struct{}{}

	for _, call := range calls {
		keys, _ := commandKeys(call)
		for _, key := range keys {
			slots[keySlot(key)] = struct{}{}
		}
	}

	return len(slots)
}

// slotViolations lists every exchange a Redis Cluster would refuse because
// its keys hash to more than one slot: a multi-key command, or a
// transaction taken as a whole.
func slotViolations(trips []redisTrip) []string {
	var violations []string

	for _, trip := range trips {
		// A transaction is judged as one unit, anything else command by
		// command: a plain pipeline is only a way to send them together.
		units := [][]redisCall{trip.calls}
		if !trip.transaction {
			units = slices.Collect(slices.Chunk(trip.calls, 1))
		}

		for _, unit := range units {
			if covered := slotsOf(unit); covered > 1 {
				violations = append(violations, fmt.Sprintf("%s spans %d slots", describeCalls(unit), covered))
			}
		}
	}

	return violations
}

// unexpectedCommands lists the commands the backends have no reason to
// send. A new command has to be added to commandKeys, with its keys, before
// the slot check can vouch for it.
func unexpectedCommands(trips []redisTrip) []string {
	var unexpected []string

	for _, trip := range trips {
		for _, call := range trip.calls {
			_, known := commandKeys(call)
			if !known {
				unexpected = append(unexpected, call.name)
			}
		}
	}

	return unexpected
}

func describeCalls(calls []redisCall) string {
	names := make([]string, 0, len(calls))

	for _, call := range calls {
		keys, _ := commandKeys(call)

		names = append(names, fmt.Sprintf("%s%v", call.name, keys))
	}

	return strings.Join(names, " ")
}

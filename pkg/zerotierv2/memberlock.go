package zerotierv2

import (
	"context"
	"errors"
	"sync"
	"time"
)

// networkLocks holds one mutex for each network ID.
var networkLocks sync.Map // network ID -> *sync.Mutex

// lockNetwork locks the member writes of one network and returns the
// function that unlocks them. Central loses status changes when member
// writes on one network overlap (F8), so the member resource writes one
// member at a time on each network.
//
// The lock is in this provider process only. Two Terraform runs at the
// same time against one network can still hit the Central race. The status
// check in setMemberStatus reports it.
func lockNetwork(networkID string) (unlock func()) {
	v, _ := networkLocks.LoadOrStore(networkID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// The lock makes the member writes of one network wait for each other. In
// an outage, each write would use its full retry budget, one after the
// other. So 100 members on one network would fail after 50 minutes. After a
// member write ran out of retries, the next writes on that network run with
// noRetry for outageWindow. They then fail at once.

// outageWindow is how long the member writes on a network skip retries after
// a member write on it ran out of retries. Read and write it inside
// outages. Tests change it.
var outageWindow = 30 * time.Second

// outages holds, for each network ID, the time of the last member write that
// ran out of retries.
var outages = struct {
	sync.Mutex
	at map[string]time.Time
}{at: map[string]time.Time{}}

// memberWriteContext returns the context for a member write on a network
// and for the reads in it. The context has noRetry when a member write on
// the network ran out of retries less than outageWindow ago.
func memberWriteContext(ctx context.Context, networkID string) context.Context {
	outages.Lock()
	defer outages.Unlock()
	if at, ok := outages.at[networkID]; ok && time.Since(at) < outageWindow {
		return noRetry(ctx)
	}
	return ctx
}

// recordMemberWrite keeps the outage mark of a network after a member
// write. A write that ran out of retries sets the mark. A write that passed
// clears it. Another error does not change it.
func recordMemberWrite(networkID string, err error) {
	outages.Lock()
	defer outages.Unlock()
	switch {
	case err == nil:
		delete(outages.at, networkID)
	case errors.Is(err, errRetriesRanOut):
		outages.at[networkID] = time.Now()
	}
}

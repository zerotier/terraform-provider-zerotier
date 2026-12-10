package zerotierv2

import "sync"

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

package pool

import "maps"

// Match encoding/json's omitempty equivalence without serializing the runtime.
// Non-optional runtime collections are already normalized by capture.
func canonicalSharedAccount(a sharedAccount) sharedAccount {
	if a.State.Scheduling != nil && len(a.State.Scheduling.DisabledModels) == 0 {
		policy := *a.State.Scheduling
		policy.DisabledModels = nil
		a.State.Scheduling = &policy
	}
	if len(a.State.PendingGroups) == 0 {
		a.State.PendingGroups = nil
	}
	if len(a.State.ModelCooldowns) == 0 {
		a.State.ModelCooldowns = nil
	}
	return a
}

// capture owns Accounts/Routes/Waiters, but leases, service times, queue turns
// and account metadata may still alias the working state. The baseline must
// never follow an in-place mutation performed inside the transaction.
func cloneSharedBaseline(r sharedState) sharedState {
	r.Accounts = maps.Clone(r.Accounts)
	for uid, a := range r.Accounts {
		a.State.ModelCooldowns = maps.Clone(a.State.ModelCooldowns)
		a.State.PendingGroups = append([]string(nil), a.State.PendingGroups...)
		if a.State.Scheduling != nil {
			policy := a.State.Scheduling.Clone()
			a.State.Scheduling = &policy
		}
		r.Accounts[uid] = a
	}
	r.Leases = maps.Clone(r.Leases)
	r.ServiceTimes = maps.Clone(r.ServiceTimes)
	r.Turns = maps.Clone(r.Turns)
	for uid, turn := range r.Turns {
		turn.Sessions = maps.Clone(turn.Sessions)
		r.Turns[uid] = turn
	}
	return r
}

package mcp

// instructions are sent to the client when it connects, so that an agent knows
// how the tools fit together before it calls any.
const instructions = `DITS tracks work that people and agents share. IDs are short, such as ACME-1.

To work on an item:
1. dits_work_inbox: what is waiting on you. Answer that first, with dits_work_answer.
2. To choose yourself, dits_work_list with ready=true: what can be picked up, most important first.
3. dits_work_lease: claim an item of any kind, so nobody else works on it. With next=true you get the most important one that is free; add wait=true to wait for one if none is, instead of polling. The lease expires (see LeaseExpiresAt).
4. dits_work_checkpoint: record progress; this also renews the lease.
5. dits_work_complete with what you did, once it is checked and in place: this also closes the item. Or dits_work_fail with why. Either stays visible to whoever comes next. If the item stays open because it needs approval, ask with dits_work_ask.
6. dits_sync only if you added items, comments or the like and the project has a server. Everything above syncs by itself, so do not call it after dits_work_complete.

If you were interrupted, the item is in your inbox: lease it again and carry on with the same attempt.`

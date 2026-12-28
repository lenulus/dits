# Lessons learned

What building and testing DITS has taught us, newest first. Add an entry when something would change how you work next time: what happened, with the evidence, and what to do from now on.

"The trial" below is a test in which three agents build a small program together, once with the DITS command line, once with its MCP tools and once with a shared TODO file.

## Measure the change itself, not the whole project

*2026-12-28.* We added a live channel so that waiting agents no longer poll the server. Rerunning the trial would have told us little: a round takes about 500 seconds, and rounds differ by more than the 2 to 3 seconds that the channel can save per wait. A two-minute test of the wait alone gave a clear answer. With five agents waiting through 20 quiet seconds, syncs went from 40 to 0, and freed work was picked up after 0.17 seconds instead of 1.8 (median of 8).

**Next time:** estimate how large the effect can be and compare it with how much the trial varies. If it would be lost in that, test the piece directly. Keep the trial for changes to how work is claimed or synced.

## Check agents' complaints against the logs

*2026-12-28.* Agents in the trial reported that their lists of work were out of date. The logs showed that the lists were right: nothing was free at that moment. What was missing was the reason, so an empty list now says why it is empty (`d027324`).

**Next time:** treat a complaint as a sign that something confused the agent, not as a diagnosis. Look up what it was really shown before fixing anything.

## If agents keep forgetting a step, build it into the tool

*2026-12-28.* Agents leased an item and did the work, but then could not complete it, as they had not started an attempt. Leasing an item now starts the attempt too (`221380b`).

**Next time:** when a step always follows another, do both in one command. More instructions are the second choice.

## Tell agents what to do, not only what went wrong

*2026-12-28.* When nothing was free, agents wrote their own loops with `sleep`. That stopped being necessary once `lease --next` could wait (`e97a26a`, `83af7b6`), and the instructions and messages named that option.

**Next time:** if the answer is "not now", say in the same message which command to run next.

## Limit what trial agents can do, not just what they are told

*2026-12-28.* In two rounds of the trial, an agent started cloud sessions that nobody wanted. The second time, its brief forbade it. It ended when the agents were started with only the tools they needed.

**Next time:** give a test agent the smallest set of tools that will do. A rule in the brief is no safeguard.

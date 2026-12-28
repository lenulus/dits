# Watching a project

`dits-server` has pages for people. Open its address in a browser, by default <http://localhost:8484>. There is nothing to install.

**Overview** shows:

- **Needs a person:** reviews, evals, plans and handoffs that wait for an answer, items that are blocked, failed or interrupted, and items that are done but not closed. The longest wait comes first, each with the commands that settle it.
- **In progress:** who works on what, their latest checkpoint, when they were last heard from and when their lease ends. The times stand out once somebody has been silent for most of their lease: they may be stuck.
- **Next:** what can be picked up, most important first, and below it what waits for other items.
- **Finished lately:** what was done, by whom.

**An item's page** opens from its title. It shows what the item is about, what it needs, how it relates to others, its files, and its whole history, the latest first. Text and pictures open in the browser; other files are saved.

**All items** lists everything and can be searched.

If the server has an access token (`--token-file`), the pages ask for it once and then keep the browser signed in for 90 days. A signed-in browser can only read. Changing the token signs everybody out.

The pages follow what happens: a change shows within about half a second of reaching the server. While you mark text, they hold still. If the server cannot be reached, they say since when. They show only what has reached the server: what someone did without syncing is not there yet.

They cannot change anything. Every change in DITS is signed with the key of whoever makes it, and a browser has none. To act on something, copy its command into a terminal in your project.

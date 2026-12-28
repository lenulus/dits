// Keeps the page up to date by fetching it again and swapping what is in it:
// when the server says that something changed or, if it cannot say, every few
// seconds.
(() => {
  const poll = 5000, clock = 30000; // clock: for "3 min ago" to stay true
  const note = document.getElementById("live");
  let last = Date.now(), busy = false, stale = false, soon = 0;
  let news = null, tried = 0;

  const inUse = page =>
    page.contains(document.activeElement) && document.activeElement.matches("input") ||
    !getSelection().isCollapsed; // someone is typing, or copying a command

  async function refresh() {
    const page = document.getElementById("page");
    if (document.hidden) return;
    if (busy || inUse(page)) { stale = true; return; }
    busy = true;
    stale = false;
    try {
      const answer = await fetch(location.href);
      if (answer.redirected) return location.reload(); // signed out
      if (!answer.ok) throw new Error(answer.status);
      const next = new DOMParser().parseFromString(await answer.text(), "text/html").getElementById("page");
      if (inUse(page)) {
        stale = true;
      } else if (next.innerHTML !== page.innerHTML) {
        const at = page.contains(document.activeElement) && document.activeElement.getAttribute("href");
        page.replaceWith(next);
        if (at) next.querySelector(`a[href="${CSS.escape(at)}"]`)?.focus({ preventScroll: true });
      }
      last = Date.now();
      note.hidden = true;
    } catch {
      note.textContent = `No answer from the server since ${new Date(last).toLocaleTimeString()}. This may be out of date.`;
      note.hidden = false;
    } finally {
      busy = false;
    }
  }

  function listen() {
    news?.close();
    tried = Date.now();
    news = new EventSource("/api/v2/changes");
    news.onmessage = () => {
      clearTimeout(soon); // changes tend to come in twos and threes
      soon = setTimeout(refresh, 200);
    };
  }

  setInterval(() => {
    if (document.hidden) return;
    const listening = news?.readyState === EventSource.OPEN;
    if (news?.readyState === EventSource.CLOSED && Date.now() - tried > clock) listen();
    if (stale || !listening || Date.now() - last > clock) refresh();
  }, poll);

  // A browser opens only a few connections to a server, so tabs out of sight
  // must not hold any.
  const look = () => {
    if (document.hidden) {
      news?.close();
      news = null;
    } else {
      listen();
    }
  };
  document.addEventListener("visibilitychange", look);
  look();
})();

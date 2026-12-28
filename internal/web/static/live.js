// Keeps the page up to date by fetching it again and swapping what is in it.
(() => {
  const every = 5000;
  const note = document.getElementById("live");
  let last = Date.now(), busy = false;

  const inUse = page =>
    page.contains(document.activeElement) && document.activeElement.matches("input") ||
    !getSelection().isCollapsed; // someone is typing, or copying a command

  async function refresh() {
    const page = document.getElementById("page");
    if (busy || document.hidden || inUse(page)) return;
    busy = true;
    try {
      const answer = await fetch(location.href, { headers: { "X-Refresh": "1" } });
      if (answer.redirected) return location.reload(); // signed out
      if (!answer.ok) throw new Error(answer.status);
      const next = new DOMParser().parseFromString(await answer.text(), "text/html").getElementById("page");
      if (next.innerHTML !== page.innerHTML && !inUse(page)) {
        const open = new Set([...page.querySelectorAll("details[open]")].map(d => d.id));
        next.querySelectorAll("details").forEach(d => { if (open.has(d.id)) d.open = true; });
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

  setInterval(refresh, every);
  document.addEventListener("visibilitychange", refresh);
})();

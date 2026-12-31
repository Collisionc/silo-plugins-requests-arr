// The page to request audiobooks. It runs on Silo's own address, so what comes from
// outside is only ever set as text, never as HTML.

const byId = (id) => document.getElementById(id);

// el makes an element with some properties and with what is in it.
function el(name, properties, ...inside) {
  const made = Object.assign(document.createElement(name), properties);
  made.append(...inside);
  return made;
}

const named = (title, format) => `“${title}” (${format.toLowerCase()})`;

let closed = false;

// close leaves nothing of the page but the reason why it cannot be used.
function close(reason) {
  closed = true;
  byId("ask").close();
  byId("open").hidden = true;
  byId("closed").textContent = reason;
  byId("closed").hidden = false;
}

// call asks the plugin, or sends it something. Its errors are for people.
// Shelfarr can take longer than Silo waits for the plugin, which then answers
// that it is not done. waiting is told, and the same call is made again.
async function call(path, { query, body, waiting } = {}) {
  const address = `books/${path}?` + new URLSearchParams({ ...query, for: byId("open").dataset.person, turn: Math.random() });
  const options = {
    ...(body && { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) }),
    signal: AbortSignal.timeout(90_000),
  };
  let response;
  try {
    response = await fetch(address, options);
    while (response.status === 202) {
      waiting?.();
      response = await fetch(address, options);
    }
  } catch {
    throw new Error("Silo is not answering. Check your connection and try again.");
  }
  const answer = await response.json().catch(() => null); // not every error is ours
  if (response.status === 401) {
    close("You have been away for a while. Go back to Silo and open this page again.");
  } else if (answer?.closed) {
    close(answer.error);
  }
  if (!response.ok || !answer) {
    throw new Error(answer?.error ?? "Something went wrong. Try again later.");
  }
  return answer;
}

// tell writes how a request is doing.
function tell(place, state) {
  place.className = state.tone;
  place.replaceChildren(el("strong", {}, state.label), el("span", { className: "detail" }, state.detail));
}

// Books that were found.

let searches = 0;
let formats = []; // those of the books that are shown, see formatOf

async function search(query) {
  const turn = ++searches;
  const say = (text) => {
    if (turn === searches) byId("status").textContent = text;
  };
  formats = [];
  byId("books").replaceChildren();
  say("Searching…");
  try {
    const { books } = await call("search", { query: { q: query }, waiting: () => say("Still searching. One of the book catalogs is slow.") });
    if (turn !== searches) return;
    byId("books").append(...books.map(card));
    say(books.length === 0
      ? "No audiobooks found. Check the spelling, or search for the title alone."
      : `${books.length} ${books.length === 1 ? "audiobook" : "audiobooks"} found. If yours is missing, add the author or enter its ISBN.`);
    refresh(); // a request can have changed since the search began
  } catch (problem) {
    say(problem.message);
  }
}

function card(book) {
  const cover = el("div", { className: "cover" });
  if (book.cover) {
    const image = el("img", { alt: "", loading: "lazy", referrerPolicy: "no-referrer", src: book.cover });
    image.addEventListener("error", () => image.remove());
    cover.append(image);
  }
  const problem = el("p", { className: "bad" });
  problem.setAttribute("role", "alert");
  return el("li", {}, cover, el("div", {},
    el("h3", { dir: "auto" }, book.title),
    el("p", { className: "muted", dir: "auto" }, [book.author, book.year].filter(Boolean).join(" · ")),
    ...book.formats.map((format) => formatOf(book, format, problem)), problem));
}

// formatOf is one format in a card: its button, or how its request is doing.
function formatOf(book, { name, order, state }, problem) {
  const label = document.createTextNode("");
  const button = el("button", { type: "button" }, label, el("span", { className: "unseen" }, " of " + book.title));
  const how = el("span", {});
  const about = el("p", { tabIndex: -1 }, name + ": ", how);
  // id is that of the request, or 0 when it is not the person's own.
  const format = { name, works: book.works, id: 0, draw };
  function draw(request) {
    const free = !request || request.again;
    const focused = [button, about].includes(document.activeElement);
    button.hidden = !free;
    about.hidden = free;
    if (!free) tell(how, request);
    if (focused) (free ? button : about).focus();
    format.id = request?.id ?? 0;
  }
  const rest = "Request " + name.toLowerCase();
  label.data = rest;
  button.addEventListener("click", async () => {
    if (label.data !== rest) return; // it is on its way
    label.data = "Requesting…";
    problem.textContent = "";
    byId("order-problem").textContent = "";
    try {
      draw(await call("requests", { body: { order } }));
    } catch (error) {
      if (problem.isConnected) {
        problem.textContent = error.message;
      } else { // the person went on to another search
        byId("order-problem").textContent = `${named(book.title, name)}: ${error.message}`;
      }
    }
    label.data = rest;
    refresh();
  });
  draw(state);
  formats.push(format);
  return el("div", {}, button, about);
}

// The person's own requests.

let refreshes = 0;
let timer;
let own = []; // the requests, the newest first
let shown; // what the list shows
const ending = new Set(); // the IDs of requests that are being cancelled

// refresh asks for the list, and again after a while. That also keeps the
// person signed in: Silo forgets a page that is silent for five minutes.
async function refresh() {
  const turn = ++refreshes;
  clearTimeout(timer);
  let soon = false;
  let text = "";
  try {
    const { requests } = await call("requests");
    if (turn !== refreshes) return;
    own = requests;
    soon = own.some((request) => request.live);
    if (own.length === 0) text = "You have not requested any audiobooks yet.";
    follow();
    show();
  } catch (problem) {
    text = problem.message;
  }
  if (turn !== refreshes || closed) return;
  if (byId("list-status").textContent !== text) byId("list-status").textContent = text;
  timer = setTimeout(refresh, soon && !document.hidden ? 30_000 : 120_000);
}

// follow shows on the books what became of their requests. One that was given
// up says nothing about a book that somebody else has requested by now.
function follow() {
  for (const format of formats) {
    const request = own.find((one) => one.id === format.id || one.format === format.name && format.works.includes(one.work));
    if (request && (format.id || !request.again)) format.draw(request);
  }
}

// show draws the list when it changed. It waits while the question is open,
// because the focus goes back to a button in the list then.
function show() {
  const now = JSON.stringify([own, ...ending]);
  if (now === shown || byId("ask").open) return;
  shown = now;
  const at = document.activeElement?.closest("#requests li")?.id;
  byId("requests").replaceChildren(...own.map(row));
  if (at) (byId(at)?.querySelector("button") ?? byId(at))?.focus();
}

function row(request) {
  const state = el("p", {});
  tell(state, request);
  const made = new Date(request.created).toLocaleDateString(undefined, { dateStyle: "medium" });
  const item = el("li", { id: "request-" + request.id, tabIndex: -1 }, el("div", {},
    el("h3", { dir: "auto" }, request.title),
    el("p", { className: "muted", dir: "auto" }, [request.format, request.author, made].filter(Boolean).join(" · ")),
    state));
  if (request.cancel) {
    const button = el("button", { type: "button", className: "small" }, ending.has(request.id) ? "Cancelling…" : "Cancel",
      el("span", { className: "unseen" }, ` the ${request.format.toLowerCase()} of ${request.title}`));
    button.addEventListener("click", () => cancel(request));
    item.append(button);
  }
  return item;
}

async function cancel(request) {
  if (ending.has(request.id)) return;
  byId("cancel-problem").textContent = "";
  const sure = await agreed(`Cancel the request for ${named(request.title, request.format)}?`);
  if (sure) ending.add(request.id);
  show();
  if (!sure) return;
  try {
    await call("cancel", { body: { id: request.id } });
  } catch (problem) {
    byId("cancel-problem").textContent = `${named(request.title, request.format)}: ${problem.message}`;
  }
  await refresh();
  ending.delete(request.id);
  show();
}

// agreed asks a question and waits for the answer.
function agreed(question) {
  const ask = byId("ask");
  byId("question").textContent = question;
  ask.returnValue = ""; // Escape leaves the last one
  ask.showModal();
  return new Promise((done) => ask.addEventListener("close", () => done(ask.returnValue === "yes"), { once: true }));
}

byId("keep").addEventListener("click", () => byId("ask").close());
byId("drop").addEventListener("click", () => byId("ask").close("yes"));
byId("search").addEventListener("submit", (event) => {
  event.preventDefault();
  const query = byId("query").value.trim();
  if (!query) return;
  const address = new URL(location);
  address.searchParams.set("q", query);
  history.replaceState(null, "", address);
  if (matchMedia("(pointer: coarse)").matches) byId("query").blur(); // the keyboard covers the books
  search(query);
});
document.addEventListener("visibilitychange", () => {
  if (!document.hidden && !closed) refresh();
});

refresh();
byId("query").value = new URLSearchParams(location.search).get("q") ?? "";
if (byId("query").value) search(byId("query").value);

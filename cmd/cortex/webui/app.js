// Cortex web UI — fetch/render/SSE-append only (GOAL.md §3 P5). No
// framework, no build step (D9); rendering logic lives in the Go
// view-model builders (cmd/cortex/webui*.go) — this file just fetches JSON
// and writes it into the DOM using the design-system classes from app.css
// (adopted from the docs/cortex-web.md mockup). Screen switching
// (projects/landscape/loops/models, plus the session screen reached via
// ?project=&session=) is a query-param + class toggle via plain <a href>
// navigation, not a router.
//
// This file keeps the core el()/apiFetch() helpers plus the
// dashboard and session fetch calls (loadDashboard/loadSession) — several
// structural tests read their endpoint URLs directly out of app.js's
// source, so those two fetches stay here. The turn composer
// (renderTurnInput, tested the same way) also stays here. Dashboard/session
// *rendering* (renderDashboard, renderSession, tool-result formatting) is
// split into dashboard.js/session.js to keep this file under the per-file
// JS size cap (webui_jscap_test.go) — both are loaded right after this file
// and, since renderDashboard/renderSession are only ever called from inside
// a fetch().then() callback (which can't run until every synchronous
// <script> tag — including dashboard.js/session.js — has already
// executed), the split is safe without a module system.

// el creates an element, assigns props, and appends children (strings
// become text nodes) — keeps the render functions below terse.
function el(tag, props, children) {
  const e = document.createElement(tag);
  if (props) {
    Object.assign(e, props);
  }
  for (const c of children || []) {
    e.appendChild(typeof c === "string" ? document.createTextNode(c) : c);
  }
  return e;
}

// queryParam reads a single query-string parameter from the page URL.
function queryParam(name) {
  return new URLSearchParams(window.location.search).get(name) || "";
}

// apiFetch issues a GET against the given /api/... path. No auth header:
// `cortex serve`'s 2026-07-19 auth model is a Host/Origin allowlist
// (serve.go's hostOriginMiddleware), not a bearer token — a same-origin
// request from this page needs no ceremony. See SECURITY.md.
function apiFetch(path) {
  return fetch(path);
}

// activeScreen/showScreen are the entire "router": a query-param read plus
// a class toggle on the matching #screen-* section and nav link.
function activeScreen() {
  if (queryParam("project") && queryParam("session")) {
    return "session";
  }
  return queryParam("screen") || "projects";
}

function showScreen() {
  const active = activeScreen();
  document.querySelectorAll(".screen").forEach((s) => s.classList.toggle("active", s.dataset.screen === active));
  document.querySelectorAll("#nav a").forEach((a) => a.classList.toggle("on", a.dataset.screen === active));
}

// loadDashboard fetches GET /api/dashboard and hands the view-model to
// renderDashboard (dashboard.js).
function loadDashboard() {
  const container = document.getElementById("dashboard");
  if (!container) {
    return;
  }
  apiFetch("/api/dashboard")
    .then((resp) => {
      if (!resp.ok) {
        throw new Error("GET /api/dashboard: " + resp.status);
      }
      return resp.json();
    })
    .then((vm) => renderDashboard(vm, container))
    .catch((err) => {
      container.textContent = "Failed to load dashboard: " + err.message;
    });
}

// renderTurnInput appends a .composer text field + submit button to the
// #session container for posting a new turn, called AFTER renderSession
// (session.js) on every render since renderSession clears and rebuilds the
// container. Renders in normal document flow at the bottom of the
// transcript — no sticky positioning needed, the container just scrolls.
function renderTurnInput(container, project, session) {
  const form = document.createElement("form");
  form.className = "composer";
  form.id = "turn-form";

  const input = document.createElement("input");
  input.type = "text";
  input.id = "turn-input";
  input.placeholder = "Message cortex…";
  form.appendChild(input);

  const button = document.createElement("button");
  button.type = "submit";
  button.className = "btn primary";
  button.textContent = "Send";
  form.appendChild(button);

  const status = el("span", { className: "status-text", id: "turn-status" });
  form.appendChild(status);

  // Image attachments (#218): a file picker and an image-URL field, rendered
  // and validated by attach.js so this file stays inside the per-file JS cap.
  // collect() answers with the attachments to send, or the reason the pick is
  // unusable — reported in `status` and the send stops, rather than shipping a
  // broken image or silently sending a turn missing one.
  const attach = renderComposerAttachments(form, status);

  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    const text = input.value.trim();
    if (!text) {
      return;
    }
    const collected = attach.collect();
    if (collected.error) {
      status.textContent = collected.error;
      return;
    }
    // Text stays required: an image-only send is not possible here by design,
    // so the coder always says what to do with the image.
    const body = { input: text };
    if (collected.attachments.length > 0) {
      body.attachments = collected.attachments;
    }
    status.textContent = "Sending…";
    button.disabled = true;
    fetch(
      "/api/projects/" + encodeURIComponent(project) + "/sessions/" + encodeURIComponent(session) + "/turn/stream",
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      },
    )
      .then((resp) => {
        if (!resp.ok) {
          throw new Error("POST turn/stream: " + resp.status);
        }
        return streamSSE(resp, {
          thinking: (payload) => {
            status.textContent = payload.active ? "Thinking…" : "";
          },
          progress: (payload) => {
            status.textContent = payload.line;
          },
          result: (payload) => {
            input.value = "";
            // Drop the pending attachment too, so a screenshot sent once does
            // not ride onto the next turn because the field still held it.
            attach.clear();
            // loadSession rebuilds the composer, so the label of a reply its
            // own test run contradicts (#221) goes in once it is done.
            Promise.resolve(loadSession()).then(() => {
              const fresh = document.getElementById("turn-status");
              if (fresh && payload.receipt_contradiction) {
                fresh.textContent = payload.receipt_contradiction;
              }
            });
          },
          error: (payload) => {
            status.textContent = "Failed: " + payload.error;
          },
        });
      })
      .catch((err) => {
        status.textContent = "Failed to send: " + err.message;
      })
      .finally(() => {
        button.disabled = false;
      });
  });

  container.appendChild(form);
}

// loadSession no-ops when the #session container is absent or the
// ?project=/&session= query params aren't both present. Rendering
// (renderSession) lives in session.js. Returns the pending load, if any.
function loadSession() {
  const container = document.getElementById("session");
  const project = queryParam("project");
  const session = queryParam("session");
  if (!container || !project || !session) {
    return;
  }
  container.textContent = "Loading session…";
  return apiFetch("/api/projects/" + encodeURIComponent(project) + "/sessions/" + encodeURIComponent(session))
    .then((resp) => {
      if (!resp.ok) {
        throw new Error("GET session: " + resp.status);
      }
      return resp.json();
    })
    .then((vm) => {
      renderSession(vm, container);
      renderTurnInput(container, project, session);
    })
    .catch((err) => {
      container.textContent = "Failed to load session: " + err.message;
    });
}

showScreen();
loadDashboard();
loadSession();

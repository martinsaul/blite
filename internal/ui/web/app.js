"use strict";
const $ = (id) => document.getElementById(id);
let current = null;
let audioOpts = { apps: [], devices: [] };

// Translations: /api/i18n has the app's language, its catalog keyed by
// the English text (plurals as forms: one, other...). A missing key shows
// in English.
let lang = "en";
let messages = {};
let plurals = new Intl.PluralRules("en");

function fill(s, args) {
  return s.replace(/\{\{\s*\.(\w+)\s*\}\}/g, (_, k) => (args && args[k] != null ? String(args[k]) : ""));
}

// t translates the English text key; args fill its {{.Placeholders}}.
function t(key, args) {
  const m = messages[key];
  return fill(typeof m === "string" ? m : key, args);
}

// n translates key in the plural form for count, which also fills {{.Count}}.
function n(key, count, args) {
  const m = messages[key];
  let s = key;
  if (typeof m === "string") s = m;
  else if (m) s = m[plurals.select(count)] || m.other || key;
  return fill(s, { ...args, Count: count });
}

async function loadI18n() {
  try {
    const r = await fetch("/api/i18n");
    if (!r.ok) return;
    const j = await r.json();
    lang = j.lang || "en";
    messages = j.messages || {};
    try { plurals = new Intl.PluralRules(lang); } catch { plurals = new Intl.PluralRules("en"); }
    document.documentElement.lang = lang;
    document.documentElement.dir = j.rtl ? "rtl" : "ltr";
  } catch { /* stays in English */ }
  translatePage();
}

// translatePage translates the page's fixed text: data-i18n is an
// element's text, data-i18n-title / -placeholder / -aria-label an attribute.
function translatePage() {
  for (const el of document.querySelectorAll("[data-i18n]")) el.textContent = t(el.dataset.i18n);
  for (const a of ["title", "placeholder", "aria-label"]) {
    for (const el of document.querySelectorAll("[data-i18n-" + a + "]")) el.setAttribute(a, t(el.getAttribute("data-i18n-" + a)));
  }
}

// For the log: which page sent a request and what the user last did there.
const tabId = Math.random().toString(36).slice(2, 8);
let lastInput = { what: "none", at: 0 };
addEventListener("pointerdown", () => (lastInput = { what: "pointer", at: Date.now() }), true);
addEventListener("keydown", (e) => (lastInput = { what: "key:" + e.key, at: Date.now() }), true);
function via() {
  const ago = Date.now() - lastInput.at;
  return lastInput.what + (lastInput.at ? " " + Math.round(ago / 1000) + "s ago" : "") + (document.hidden ? " hidden" : "");
}

// The header spinner: requests that take a while, and a call
// that is connecting.
let pending = 0;
let connecting = false;
function showBusy() { $("busy").hidden = !(pending > 0 || connecting); }

async function post(path, body) {
  pending++;
  const slow = setTimeout(showBusy, 300);
  try {
    return await postNow(path, body);
  } finally {
    clearTimeout(slow);
    pending--;
    showBusy();
  }
}

async function postNow(path, body) {
  const r = await fetch(path, {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-Blite": "1", "X-Blite-Tab": tabId, "X-Blite-Via": via() },
    body: JSON.stringify(body || {}),
  });
  const j = await r.json().catch(() => ({ error: "HTTP " + r.status }));
  if (!r.ok) throw new Error(j.error || "HTTP " + r.status);
  return j;
}

function showError(msg) {
  const e = $("error");
  e.textContent = msg || "";
  e.hidden = !msg;
}

function busy(btn, on) { btn.disabled = on; }

async function refresh() {
  const r = await fetch("/api/state");
  if (!r.ok) { $("status").textContent = t("disconnected from Bellion Share"); return; }
  const st = await r.json();
  if ((r.headers.get("Content-Language") || lang) !== lang) { // changed in the app
    await loadI18n();
    loadSources();
  }
  render(st);
}

function render(st) {
  current = st;
  const s = st.session;
  connecting = !!(st.reconnecting || (s && (s.reconnecting || (s.members || []).some((m) => m.state === "connecting" || m.state === "reconnecting"))));
  showBusy();
  $("version").textContent = st.version ? "v" + st.version : "";
  $("updateNudge").hidden = !(s && s.updateRecommended);
  renderUpdate(st.update, !!s);
  $("autostartRow").hidden = st.autostart === undefined;
  $("reachRow").hidden = !st.reach;
  if (st.reach) {
    $("reachRow").textContent = st.reach.text;
    $("reachRow").className = st.reach.ok ? "small muted" : "small warn";
  }
  renderLogs(st.logs);
  $("autostart").checked = !!st.autostart;
  $("lobby").hidden = !!s;
  $("call").hidden = !s;
  $("status").textContent = s ? t("in a session") : t("not in a session");
  if (st.error) showError(st.error);
  if (document.activeElement !== $("myName")) $("myName").value = st.name || "";
  $("myTag").textContent = st.tag ? "#" + st.tag : "";
  renderReconnecting(s, !!st.reconnecting);
  if (!s) return;
  $("room").textContent = s.room;
  $("encState").textContent = s.encrypted ? t("End-to-end encrypted") : t("Not end-to-end encrypted");
  renderPadlock(s);
  const others = (s.members || []).filter((m) => m.state === "connected");
  $("safetyRow").hidden = others.length === 0;
  $("safety").textContent = s.safety || "";
  renderSourcePick(s);
  $("shareHint").hidden = (!!s.source && s.source !== "none") || !!s.sourceNote;
  if (s.sourceNote && s.sourceNote !== lastSourceNote) loadSources(); // a closed window leaves the list
  lastSourceNote = s.sourceNote || "";
  $("encoder").textContent = s.encoder ? t("Encoding with {{.Encoder}}", { Encoder: s.encoder }) : "";
  $("srcNote").hidden = !s.sourceNote;
  $("srcNote").textContent = s.sourceNote || "";
  $("resNote").hidden = !s.resolutionNote;
  $("resNote").textContent = s.resolutionNote || "";
  renderAudio(s);
  renderRelay(s);
  if (document.activeElement !== $("resolution")) $("resolution").value = s.resolution || "720p";
  if (document.activeElement !== $("mode")) $("mode").value = s.mode || "desktop";
  $("autoWatch").checked = s.autoWatch !== false;
  $("originalOnly").checked = !!s.originalOnly;
  const sharingSelf = !!s.source && s.source !== "none";
  $("preview").checked = s.selfEye === "open";
  $("preview").disabled = !sharingSelf;
  const tb = $("members").querySelector("tbody");
  tb.replaceChildren();
  const ms = s.members || [];
  $("alone").hidden = ms.length > 0;
  $("members").hidden = ms.length === 0;
  const bad = ms.filter((m) => m.state === "untrusted").map((m) => m.name);
  $("untrusted").hidden = bad.length === 0;
  $("untrusted").textContent = bad.length
    ? t("Refused to connect to {{.Names}}: their encryption keys didn't match their identity. The connection may be intercepted.", { Names: bad.join(", ") })
    : "";
  for (const m of ms) {
    const tr = document.createElement("tr");
    const cells = [nameWithTag(m), null, sendText(m), null, m.pair || ""];
    cells.forEach((v, i) => {
      const td = document.createElement("td");
      if (i === 1) {
        const dot = document.createElement("span");
        dot.className = "dot " + m.state;
        td.append(dot, stateText(m.state));
      } else if (i === 0) {
        td.append(v);
        if (m.owner) {
          const b = document.createElement("span");
          b.className = "badge";
          b.textContent = t("owner");
          td.append(b);
        }
        if (m.relay) {
          const b = document.createElement("span");
          b.className = "badge";
          b.textContent = t("relay");
          b.title = n("Relays video for {{.Count}} people", m.relayFor || 0);
          td.append(b);
        }
        const via = viaText(m);
        if (via && m.sharing) {
          const w = document.createElement("div");
          w.className = m.viaCheck === "altering" ? "warn" : "muted small";
          w.textContent = via;
          td.append(w);
        }
        if (m.keyChanged) {
          const w = document.createElement("div");
          w.className = "warn";
          w.textContent = t("New device or key since you last saw this name.");
          td.append(w);
        }
      } else if (i === 3) {
        linkCell(td, m);
      } else td.textContent = v;
      if (i === 0 && m.client) {
        const c = document.createElement("div");
        c.className = "muted small";
        c.textContent = m.client;
        td.append(c);
      }
      if (i === 0 && m.recv) {
        const r = document.createElement("div");
        r.className = "muted small";
        r.textContent = t("you get {{.Resolution}}", { Resolution: m.recv === 2160 ? "4K" : m.recv + "p" });
        td.append(r);
      }
      if (i === 0 && m.notice) {
        const n = document.createElement("div");
        n.className = "warn";
        n.textContent = m.notice;
        td.append(n);
      }
      tr.append(td);
    });
    tr.append(peerControls(m));
    tr.append(ownerControls(m, s.isOwner));
    tb.append(tr);
  }
  $("ownerCol").hidden = !s.isOwner;
  const owner = ms.find((m) => m.owner);
  $("ownerLine").textContent = s.isOwner
    ? t("You own this room: you can make someone else the owner, or remove people.")
    : owner ? t("{{.Name}} owns this room.", { Name: owner.name + (owner.tag ? "#" + owner.tag : "") }) : "";
  $("idKey").textContent = s.idKey || "";
}

// nameWithTag renders name#tag, the tag muted: the tag comes from the
// member's identity key, so it tells two people with the same name apart.
function nameWithTag(m) {
  const f = document.createDocumentFragment();
  f.append(m.name);
  if (m.tag) {
    const t = document.createElement("span");
    t.className = "tag";
    t.textContent = "#" + m.tag;
    f.append(t);
  }
  return f;
}

// The padlock (bottom right) shows the session's encryption: closed when
// on, open when off. Grey is status only; the owner of an unencrypted
// session gets a white one that turns encryption on for everyone, for good.
const lockClosed = "M18 8h-1V6c0-2.76-2.24-5-5-5S7 3.24 7 6v2H6c-1.1 0-2 .9-2 2v10c0 1.1.9 2 2 2h12c1.1 0 2-.9 2-2V10c0-1.1-.9-2-2-2zm-6 9c-1.1 0-2-.9-2-2s.9-2 2-2 2 .9 2 2-.9 2-2 2zm3.1-9H8.9V6c0-1.71 1.39-3.1 3.1-3.1 1.71 0 3.1 1.39 3.1 3.1v2z";
const lockOpen = "M12 17c1.1 0 2-.9 2-2s-.9-2-2-2-2 .9-2 2 .9 2 2 2zm6-9h-1V6c0-2.76-2.24-5-5-5S7 3.24 7 6h1.9c0-1.71 1.39-3.1 3.1-3.1 1.71 0 3.1 1.39 3.1 3.1v2H6c-1.1 0-2 .9-2 2v10c0 1.1.9 2 2 2h12c1.1 0 2-.9 2-2V10c0-1.1-.9-2-2-2zm0 12H6V10h12v10z";
function renderPadlock(s) {
  const p = $("padlock");
  const can = !s.encrypted && !!s.isOwner;
  p.innerHTML = '<svg viewBox="0 0 24 24"><path d="' + (s.encrypted ? lockClosed : lockOpen) + '"/></svg>';
  p.classList.toggle("can", can);
  p.disabled = !can;
  p.title = s.encrypted ? t("End-to-end encrypted")
    : can ? t("Not end-to-end encrypted: click to turn encryption on for everyone") : t("Not end-to-end encrypted");
  const w = $("unencrypted");
  w.hidden = !!s.encrypted;
  w.textContent = s.isOwner
    ? t("Unencrypted connection: this session isn't end-to-end encrypted. Click the padlock at the bottom right to turn encryption on.")
    : t("Unencrypted connection: this session isn't end-to-end encrypted.");
}

let toastTimer = null;
function showToast(msg) {
  const t = $("toast");
  t.textContent = msg;
  t.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { t.hidden = true; }, 10000);
}

// ownerControls (room owner only): hand the room over, or remove someone,
// for now (disconnect) or for good (ban).
function ownerControls(m, isOwner) {
  const td = document.createElement("td");
  td.hidden = !isOwner;
  if (!isOwner) return td;
  const box = document.createElement("div");
  box.className = "btns";
  td.append(box);
  const btn = (label, title, f) => {
    const b = document.createElement("button");
    b.type = "button";
    b.textContent = label;
    b.title = title;
    b.onclick = () => {
      showError("");
      busy(b, true);
      f().then((r) => { if (r && r.state) render(r.state); })
        .catch((e) => showError(e.message || String(e)))
        .finally(() => busy(b, false));
    };
    box.append(b);
  };
  if (m.state === "connected") {
    btn(t("Make owner"), t("Give {{.Name}} ownership of the room", { Name: m.name }), () =>
      confirm(t("Make {{.Name}} the owner? You can't take it back yourself.", { Name: m.name }))
        ? post("/api/transfer", { id: m.id }) : Promise.resolve());
  }
  btn(t("Disconnect"), t("Remove {{.Name}} from the call; they can rejoin with the link", { Name: m.name }), () =>
    confirm(t("Disconnect {{.Name}}? They can rejoin with the link.", { Name: m.name }))
      ? post("/api/kick", { id: m.id, ban: false }) : Promise.resolve());
  btn(t("Ban"), t("Remove {{.Name}} and keep them out of this room", { Name: m.name }), () =>
    confirm(t("Ban {{.Name}}? They won't be able to rejoin this room.", { Name: m.name }))
      ? post("/api/kick", { id: m.id, ban: true }) : Promise.resolve());
  return td;
}

// renderReconnecting shows a banner while our link to the server, or to a
// member, is being restored; the call keeps playing underneath.
let reconnTimer = null;
function renderReconnecting(s, appReconn) {
  const peers = s ? (s.members || []).filter((m) => m.state === "reconnecting").map((m) => m.name) : [];
  const server = !!(s && s.reconnecting);
  const rejoining = !s && !!appReconn;
  const show = () => {
    const parts = [];
    if (server) {
      const left = Math.max(0, Math.round((Date.parse(s.giveUpAt) - Date.now()) / 1000));
      parts.push(t("Reconnecting to the server... giving up in {{.Seconds}} s. The call keeps going meanwhile.", { Seconds: left }));
    } else if (rejoining) {
      parts.push(t("Reconnecting..."));
    }
    if (peers.length) parts.push(t("Reconnecting to {{.Names}}...", { Names: peers.join(", ") }));
    $("reconnText").textContent = parts.join(" ");
  };
  $("reconnBanner").hidden = !server && !rejoining && peers.length === 0;
  clearInterval(reconnTimer);
  reconnTimer = null;
  if (server) reconnTimer = setInterval(show, 1000);
  show();
}

// renderRelay shows the relays (the server's plan), the volunteers standing
// by, and our button to volunteer, withdraw, or stop relaying.
function renderRelay(s) {
  const paused = !!s.relayPaused;
  const relays = s.relay || [];
  const waiting = s.relayWaiting || [];
  const meRelay = relays.find((e) => e.me);
  const meWaiting = waiting.some((e) => e.me);
  const mine = relays.find((e) => e.mine);
  const people = (s.members || []).length + 1;
  const others = relays.filter((e) => !e.me).map((e) => e.name);
  $("relayMode").textContent = paused
    ? n("Relay mode is paused: someone in the room runs an older Bellion Share, whose relay mode serves rooms of up to {{.Count}} people, and this room has {{.People}}. Everyone sends their video to everyone until the room gets smaller or everyone has updated.", s.relayMaxPeers, { People: people })
    : relays.length === 0
    ? t("Everyone sends their video to everyone (full mesh). Members with a fast upload can volunteer as relays: the others then send their video only to a relay, which forwards it. Big rooms use several relays.")
    : meRelay
      ? (others.length
        ? n("You relay for {{.Count}} people, together with {{.Names}}.", meRelay.children || 0, { Names: others.join(", ") })
        : n("You relay for {{.Count}} people", meRelay.children || 0))
      : relays.length > 1
        ? n("Your video goes through {{.Relay}}, one of {{.Count}} relays.", relays.length, { Relay: mine ? mine.name : relays[0].name })
        : t("Your video goes through {{.Relay}}.", { Relay: mine ? mine.name : relays[0].name });
  const item = (text) => {
    const li = document.createElement("li");
    li.textContent = text;
    return li;
  };
  const relaying = (e) => e.me ? n("You (relaying for {{.Count}} people)", e.children || 0)
    : e.mine ? n("{{.Name}} (relaying for {{.Count}} people), your relay", e.children || 0, { Name: e.name })
    : n("{{.Name}} (relaying for {{.Count}} people)", e.children || 0, { Name: e.name });
  $("relayQueue").replaceChildren(
    ...relays.map((e) => item(relaying(e))),
    ...waiting.map((e) => item(e.me ? t("You (standing by)") : t("{{.Name}} (standing by)", { Name: e.name }))));
  $("relayQueue").hidden = relays.length + waiting.length === 0;
  $("relayBtn").textContent = meRelay ? t("Stop relaying") : meWaiting ? t("Leave the relay queue") : t("Volunteer as relay");
  const mesh = relays.length === 0;
  $("meshWarn").hidden = !(mesh && people > s.meshComfortPeers);
  const times = n("{{.Count}} times", people - 1);
  $("meshWarn").textContent = paused
    ? n("{{.Count}} people in a full mesh: everyone who shares uploads their screen {{.Times}}, which most home connections can't sustain. Expect lower quality, or have someone with a fast upload volunteer as relay once the room has {{.Max}} or fewer people, or everyone has updated.", people, { Times: times, Max: s.relayMaxPeers })
    : n("{{.Count}} people in a full mesh: everyone who shares uploads their screen {{.Times}}, which most home connections can't sustain. Expect lower quality, or have someone with a fast upload volunteer as relay.", people, { Times: times });
  $("relayBtn").onclick = () => post("/api/relay", { on: !meRelay && !meWaiting }).catch(showError);
  $("relayRefused").hidden = !s.relayRefused;
}

// peerControls returns the cells for our viewer settings of one peer: watching
// eye toggle + best video quality (Best / Low), and playback volume / mute.
function peerControls(m) {
  const frag = document.createDocumentFragment();
  const curQuality = m.quality === "low" ? "low" : "auto";
  const set = (patch) =>
    post("/api/peer", { id: m.id, quality: curQuality, volume: m.volume, muted: !!m.muted, ...patch })
      .then((r) => render(r.state))
      .catch(showError);

  const eyeBtn = document.createElement("button");
  eyeBtn.type = "button";
  eyeBtn.className = "small";
  eyeBtn.disabled = !m.sharing;
  eyeBtn.setAttribute("aria-pressed", m.watching ? "true" : "false");
  eyeBtn.textContent = !m.sharing ? t("Not sharing") : m.watching ? t("Stop watching") : t("Watch");
  eyeBtn.title = !m.sharing ? t("Not sharing video") : m.watching ? t("Stop watching their video") : t("Watch their video");
  eyeBtn.onclick = async () => {
    busy(eyeBtn, true);
    try { render((await post("/api/watch", { id: m.id })).state); }
    catch (e) { showError(e.message); }
    finally { busy(eyeBtn, false); }
  };

  const q = document.createElement("select");
  for (const [v, label] of [["auto", t("Best")], ["low", t("Low")]]) {
    q.append(new Option(label, v, false, v === curQuality));
  }
  q.onchange = () => set({ quality: q.value });

  const videoBox = document.createElement("div");
  videoBox.className = "btns";
  videoBox.append(eyeBtn, q);

  const vol = document.createElement("input");
  vol.type = "range";
  vol.min = "0";
  vol.max = "200";
  vol.value = String(Math.round((m.volume ?? 1) * 100));
  vol.title = vol.value + "%";
  vol.onchange = () => set({ volume: Number(vol.value) / 100 });
  const mute = document.createElement("label");
  const cb = document.createElement("input");
  cb.type = "checkbox";
  cb.checked = !!m.muted;
  cb.onchange = () => set({ muted: cb.checked });
  mute.append(cb, t("Mute"));
  const volBox = document.createElement("div");
  volBox.className = "volume";
  volBox.append(vol, mute);
  for (const el of [videoBox, volBox]) {
    const td = document.createElement("td");
    td.append(el);
    frag.append(td);
  }
  return frag;
}

// renderUpdate shows Molt update state: available build, problems, and the
// outcome of the last update. Installing restarts Bellion Share; during a call
// the new build rejoins it.
function renderUpdate(u, inSession) {
  $("updateBox").hidden = !u;
  if (!u) return;
  $("updResult").hidden = !u.result;
  $("updResult").querySelector("span").textContent = u.result || "";
  $("updAvail").hidden = !u.available;
  $("updAvail").querySelector("strong").textContent = u.available
    ? u.mandatory ? t("Required update: Bellion Share {{.Version}}", { Version: u.available }) : t("Update available: Bellion Share {{.Version}}", { Version: u.available })
    : "";
  $("updNotes").textContent = u.notes || "";
  $("updInstall").hidden = !u.canApply;
  $("updWait").hidden = !(u.available && u.canApply && inSession);
  $("updProblem").hidden = !u.problem;
  $("updProblem").textContent = u.problem || "";
  const status = [t("Channel: {{.Channel}}.", { Channel: u.channel })];
  if (u.checking) status.push(t("Checking..."));
  else if (u.checked && !u.available) status.push(t("Up to date (checked {{.Time}} UTC).", { Time: u.checked }));
  if (u.available && !u.canApply) status.push(t("This copy can't update itself; install the new release package."));
  $("updStatus").textContent = status.join(" ");
}

// pendingSource is the source we asked for while Bellion Share is still switching
// to it. Starting a capture and encoder can take seconds, and state
// updates during the switch still carry the old source: without this the
// pick snaps back and people click again.
let pendingSource = null;
let lastSourceNote = "";

// renderSourcePick checks the pending source, else the one being shared,
// and locks the choices while a switch is underway.
function renderSourcePick(s) {
  const want = pendingSource || (s && s.source) || "none";
  for (const el of document.querySelectorAll("input[name=src]")) {
    el.checked = el.value === want;
    el.disabled = !!pendingSource;
  }
  $("srcBusy").hidden = !pendingSource;
  $("srcBusy").textContent = pendingSource ? switchingText(pendingSource) : "";
}

function switchingText(kind) {
  const el = document.querySelector("input[name=src][value=\"" + CSS.escape(kind) + "\"]");
  const text = el && el.parentElement ? el.parentElement.textContent.trim() : "";
  return text ? t("Switching to “{{.Source}}”... this can take a few seconds.", { Source: text })
    : t("Switching to the new source... this can take a few seconds.");
}

async function setSource(kind) {
  if (pendingSource) return;
  showError("");
  pendingSource = kind;
  renderSourcePick(current && current.session);
  let st;
  try { st = (await post("/api/source", { kind })).state; }
  catch (e) {
    pendingSource = null;
    showError(t("Couldn't switch what you share: {{.Err}}", { Err: e.message }));
    refresh();
    return;
  }
  pendingSource = null;
  render(st);
}

// loadSources lists monitors and windows as more video source choices.
async function loadSources() {
  const r = await fetch("/api/sources");
  if (!r.ok) return;
  const j = await r.json();
  $("sourcesErr").textContent = j.error ? t("Can't list windows: {{.Err}}", { Err: j.error }) : "";
  // Monitors and windows, then the cameras under their own heading.
  const box = $("targets"), cams = $("cameras");
  box.replaceChildren();
  cams.replaceChildren();
  for (const tg of j.targets || []) {
    const lab = document.createElement("label");
    const rb = document.createElement("input");
    rb.type = "radio";
    rb.name = "src";
    rb.value = tg.source;
    rb.checked = (pendingSource || (current && current.session && current.session.source)) === tg.source;
    rb.disabled = !!pendingSource;
    rb.onchange = () => setSource(tg.source);
    if (tg.kind === "camera") {
      lab.append(rb, tg.name);
      cams.append(lab);
      continue;
    }
    lab.append(rb, tg.kind === "monitor" ? t("Monitor: {{.Name}}", { Name: tg.name }) : t("Window: {{.Name}}", { Name: tg.name }));
    box.append(lab);
  }
  $("camerasHead").hidden = cams.hidden = cams.childElementCount === 0;
}

async function loadAudio() {
  const r = await fetch("/api/audio");
  if (!r.ok) return;
  audioOpts = await r.json();
  $("audioErr").textContent = audioOpts.error ? t("Audio capture unavailable: {{.Err}}", { Err: audioOpts.error }) : "";
  if (current && current.session) renderAudio(current.session);
}

function renderAudio(s) {
  const a = s.audio || { mode: "none" };
  for (const el of document.querySelectorAll("input[name=amode]")) el.checked = el.value === a.mode;
  const chosen = new Set(a.apps || []);
  const list = $("appList");
  list.replaceChildren();
  const apps = audioOpts.apps || [];
  if (apps.length === 0) {
    const p = document.createElement("p");
    p.className = "muted small";
    p.textContent = t("No apps are playing audio right now.");
    list.append(p);
  }
  for (const app of apps) {
    const lab = document.createElement("label");
    const cb = document.createElement("input");
    cb.type = "checkbox";
    cb.value = app.key;
    cb.checked = chosen.has(app.key);
    cb.onchange = () => setAudio("apps");
    lab.append(cb, app.name + (app.pid ? " (" + app.pid + ")" : ""));
    list.append(lab);
  }
  const sel = $("output");
  const prev = s.output || "";
  sel.replaceChildren(new Option(t("System default"), ""));
  for (const d of audioOpts.devices || []) sel.append(new Option(d.name, d.id));
  sel.value = prev;
}

async function setAudio(mode) {
  const apps = [...document.querySelectorAll("#appList input:checked")].map((c) => c.value);
  try {
    render((await post("/api/audio", { mode, apps })).state);
  } catch (e) { showError(e.message); refresh(); }
}

function renderLogs(l) {
  $("logsBox").hidden = !l;
  if (!l) return;
  $("logsDir").textContent = l.file || l.dir || t("none");
  $("logsGuardRow").hidden = !l.guard;
  $("logsGuardRow").textContent = l.guard ? t("Crash guard: {{.State}}", { State: l.guard }) : "";
  $("logsErr").hidden = !l.error;
  $("logsErr").textContent = l.error ? t("Can't write log files: {{.Err}}", { Err: l.error }) : "";
  $("logsReport").textContent = l.report || "";
}

function wire() {
  $("createBtn").onclick = async () => {
    showError("");
    busy($("createBtn"), true);
    try { render((await post("/api/create", { password: $("createPw").value, e2ee: $("createE2EE").checked })).state); }
    catch (e) { showError(e.message); }
    finally { busy($("createBtn"), false); }
  };
  $("joinBtn").onclick = async () => {
    showError("");
    busy($("joinBtn"), true);
    try { render((await post("/api/join", { link: $("joinLink").value })).state); }
    catch (e) { showError(e.message); }
    finally { busy($("joinBtn"), false); }
  };
  $("nameBtn").onclick = async () => {
    showError("");
    busy($("nameBtn"), true);
    try { await post("/api/name", { name: $("myName").value }); $("myName").blur(); }
    catch (e) { showError(e.message); }
    finally { busy($("nameBtn"), false); }
  };
  $("myName").onkeydown = (e) => { if (e.key === "Enter") $("nameBtn").click(); };
  $("padlock").onclick = () => {
    const p = $("padlock");
    if (p.disabled || !confirm(t("Turn on encryption for everyone? This can't be turned off."))) return;
    busy(p, true);
    post("/api/encrypt").then((r) => { if (r && r.state) render(r.state); })
      .catch((e) => showToast(e.message || String(e)))
      .finally(() => { if (current && current.session) renderPadlock(current.session); });
  };
  $("leaveBtn").onclick = async () => {
    try { render((await post("/api/leave")).state); } catch (e) { showError(e.message); }
  };
  $("copyBtn").onclick = async () => {
    const link = current && current.session && current.session.link;
    if (!link) return;
    try { await navigator.clipboard.writeText(link); $("copyBtn").textContent = t("Copied"); }
    catch { prompt(t("Copy this link:"), link); }
    setTimeout(() => ($("copyBtn").textContent = t("Copy share link")), 1500);
  };
  for (const el of document.querySelectorAll("input[name=src]")) el.onchange = () => setSource(el.value);
  $("refreshSources").onclick = loadSources;
  $("originalOnly").onchange = async () => {
    try { render((await post("/api/originalonly", { on: $("originalOnly").checked })).state); }
    catch (e) { showError(e.message); refresh(); }
  };
  $("autoWatch").onchange = async () => {
    try { render((await post("/api/autowatch", { on: $("autoWatch").checked })).state); }
    catch (e) { showError(e.message); refresh(); }
  };
  $("preview").onchange = async () => {
    try { render((await post("/api/watch", { id: "self" })).state); }
    catch (e) { showError(e.message); refresh(); }
  };
  $("resolution").onchange = async () => {
    try { render((await post("/api/resolution", { res: $("resolution").value })).state); } catch (e) { showError(e.message); }
  };
  $("mode").onchange = async () => {
    try { render((await post("/api/mode", { mode: $("mode").value })).state); } catch (e) { showError(e.message); }
  };
  $("logsSend").onclick = async () => {
    busy($("logsSend"), true);
    try { render((await post("/api/logs/send")).state); } catch (e) { showError(e.message); refresh(); }
    finally { busy($("logsSend"), false); }
  };
  $("diagCopy").onclick = async () => {
    try {
      const r = await fetch("/api/diagnostics");
      const j = await r.json();
      if (!r.ok) throw new Error(j.error || "HTTP " + r.status);
      await navigator.clipboard.writeText(j.text);
      $("logsReport").textContent = t("Diagnostics copied: paste them into your bug report.");
    } catch (e) { showError(t("Couldn't copy diagnostics: {{.Err}}", { Err: e.message })); }
  };
  $("feedbackOpen").onclick = () => {
    $("fbStatus").textContent = "";
    $("feedback").showModal();
    $("fbText").focus();
  };
  $("fbCancel").onclick = () => $("feedback").close();
  $("feedbackForm").onsubmit = async (e) => {
    e.preventDefault();
    const kind = document.querySelector("input[name=fbKind]:checked").value;
    $("fbSend").disabled = true;
    $("fbStatus").textContent = t("Sending...");
    try {
      await post("/api/feedback", { kind, text: $("fbText").value, diagnostics: $("fbDiag").checked });
      $("fbText").value = "";
      $("fbStatus").textContent = "";
      $("feedback").close();
      $("logsReport").textContent = t("Thanks for telling us. Your feedback was sent.");
    } catch (err) {
      $("fbStatus").textContent = err.message;
    } finally {
      $("fbSend").disabled = false;
    }
  };
  $("logsOpen").onclick = async () => {
    try { await post("/api/logs/open"); } catch (e) { showError(e.message); }
  };
  $("autostart").onchange = async () => {
    try { render((await post("/api/autostart", { on: $("autostart").checked })).state); } catch (e) { showError(e.message); }
  };
  $("updCheck").onclick = async () => {
    try { render((await post("/api/update/check")).state); } catch (e) { showError(e.message); }
  };
  $("updInstall").onclick = async () => {
    busy($("updInstall"), true);
    try {
      await post("/api/update/install");
      $("updStatus").textContent = current && current.session
        ? t("Installing. Bellion Share restarts and rejoins the call in a few seconds.")
        : t("Installing. Bellion Share will restart in a moment.");
    } catch (e) { showError(e.message); busy($("updInstall"), false); refresh(); }
  };
  $("updDismiss").onclick = async () => {
    try { render((await post("/api/update/dismiss")).state); } catch (e) { showError(e.message); }
  };
  for (const el of document.querySelectorAll("input[name=amode]")) {
    el.onchange = () => setAudio(el.value);
  }
  $("refreshApps").onclick = loadAudio;
  $("output").onchange = async () => {
    try { render((await post("/api/output", { device: $("output").value })).state); }
    catch (e) { showError(e.message); }
  };
  const es = new EventSource("/api/events");
  es.addEventListener("change", refresh);
  es.onerror = () => { $("status").textContent = t("reconnecting to Bellion Share..."); };
}

wire();
loadI18n().then(() => { loadSources(); return refresh(); }).then(loadAudio);

// What we send them, and why it is less than our best (as the app's
// window says it).
function layerText(layer) {
  switch (layer) {
    case "high": return t("full quality");
    case "low": return t("low quality");
    case "off": return t("nothing");
  }
  return layer || "";
}

function limitText(limit) {
  switch (limit) {
    case "viewer": return t("their choice");
    case "bandwidth": return t("their link");
    case "upload": return t("upload limit");
    case "cpu": return t("your CPU");
  }
  return limit;
}

function sendText(m) {
  let s = layerText(m.layer);
  if (s && m.limit) s = t("{{.What}} ({{.Why}})", { What: s, Why: limitText(m.limit) });
  if (m.auto) {
    const a = m.auto === "off" ? t("paused: windows minimized") : t("low: small tile");
    s = s ? t("{{.First}}, {{.Second}}", { First: s, Second: a }) : a;
  }
  return s;
}

// stateText is a member's connection state in words.
function stateText(state) {
  switch (state) {
    case "unreachable": return t("can't connect, retrying");
    case "untrusted": return t("refused: keys don't match");
    case "connected": return t("connected");
    case "connecting": return t("connecting");
    case "reconnecting": return t("reconnecting");
  }
  return state;
}

// The link cell: round trip and loss, rates, frames, and a hint.
function linkCell(td, m) {
  const lines = [];
  const loss = m.loss ? t("{{.Percent}}% loss", { Percent: (m.loss * 100).toFixed(1) }) : "";
  if (m.rttMs || m.loss) lines.push((m.rttMs ? m.rttMs + " ms" : "") + (m.rttMs && loss ? ", " : "") + loss);
  if (m.txKbps || m.rxKbps) lines.push(t("out {{.Out}}, in {{.In}}", { Out: kbps(m.txKbps), In: kbps(m.rxKbps) }));
  const fps = m.fpsIn ? t("{{.Fps}} fps in", { Fps: m.fpsIn }) : "";
  const frames = m.frames ? n("{{.Count}} frames", m.frames) : "";
  if (fps || frames) lines.push(fps + (fps && frames ? ", " : "") + frames);
  lines.forEach((l, i) => {
    const d = document.createElement("div");
    d.className = i > 0 ? "muted small nowrap" : "nowrap";
    d.textContent = l;
    td.append(d);
  });
  if (m.hint) {
    const h = document.createElement("div");
    h.className = "warn small";
    h.textContent = m.hint;
    td.append(h);
  }
}

function kbps(k) {
  return k >= 1000 ? (k / 1000).toFixed(1) + " Mbit/s" : (k || 0) + " kbit/s";
}

// viaText says which relay a member's video comes through, and whether it
// checks out against the fingerprints their client sends ("" = direct).
function viaText(m) {
  if (!m.via) return "";
  const d = { Relay: m.via };
  if (m.viaCheck === "altering") return t("{{.Relay}} may be altering this video", d);
  if (m.viaCheck === "ok") return m.viaReencoded ? t("reduced by {{.Relay}}", d) : t("via {{.Relay}}", d);
  return m.viaReencoded ? t("reduced by {{.Relay}}, unverified", d) : t("via {{.Relay}}, unverified", d);
}

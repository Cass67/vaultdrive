import { api } from "./api.js?v=9";

const state = {
  status: null,
  view: "drive", // drive | favorites | recent | videos | photos | audio | trash | insights | migrate | settings
  layout: localStorage.getItem("vd_layout") || "grid",
  sortBy: localStorage.getItem("vd_sort") || "name-asc",
  breadcrumbs: [{ id: "root", name: "VaultDrive" }],
  files: [],
  favoriteIds: new Set(),
  selectedIds: new Set(),
  search: "",
  uploading: null, // { percent, count }
  preview: {
    open: false,
    list: [],
    index: -1,
    idleTimer: null,
    tsPlayer: null,
    rawText: "",
  },
  megaCrumbs: [{ id: "", name: "MEGA Cloud Drive" }],
  megaTree: null,
  megaSelected: new Set(),
  clipboard: null, // { ids: string[], label: string }
  destCrumbs: [{ id: "root", name: "VaultDrive" }],
  destFiles: [],
  migration: null,
  sseClose: null,
};

const videoThumbCache = new Map(); // id -> dataURL | 'fail'
const thumbQueue = [];
let activeThumbJobs = 0;
let thumbObserver = null;

const $ = (sel) => document.querySelector(sel);
const mainEl = $("#main-content");

// --- Utilities ---

function formatBytes(bytes) {
  if (!bytes || bytes <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  const i = Math.min(
    Math.floor(Math.log(bytes) / Math.log(1024)),
    units.length - 1,
  );
  return `${(bytes / Math.pow(1024, i)).toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
}

function formatDate(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  return isNaN(d.getTime())
    ? "—"
    : d.toLocaleDateString(undefined, {
        month: "short",
        day: "numeric",
        year: "numeric",
      });
}

function iconFor(item) {
  if (item.isFolder) return "📁";
  switch (item.category) {
    case "video":
      return "🎬";
    case "audio":
      return "🎵";
    case "image":
      return "🖼️";
    case "pdf":
      return "📕";
    case "text":
      return "📄";
    case "archive":
      return "🗜️";
    default:
      return "📦";
  }
}

function esc(s) {
  return String(s ?? "").replace(
    /[&<>"']/g,
    (c) =>
      ({
        "&": "&amp;",
        "<": "&lt;",
        ">": "&gt;",
        '"': "&quot;",
        "'": "&#39;",
      })[c],
  );
}

function toast(msg, isError = false) {
  const el = document.createElement("div");
  el.className = `toast ${isError ? "error" : ""}`;
  el.textContent = msg;
  $("#toasts").appendChild(el);
  setTimeout(() => el.remove(), 4200);
}

// --- Modal helpers ---

function openPrompt(title, defaultVal, submitLabel) {
  return new Promise((resolve) => {
    const modal = $("#prompt-modal");
    const input = $("#prompt-input");
    $("#prompt-title").textContent = title;
    $("#prompt-submit").textContent = submitLabel || "Save";
    input.value = defaultVal || "";
    modal.classList.remove("hidden");
    setTimeout(() => {
      input.focus();
      input.select();
    }, 20);

    const cleanup = (val) => {
      modal.classList.add("hidden");
      $("#prompt-form").onsubmit = null;
      $("#prompt-cancel").onclick = null;
      $("#prompt-close").onclick = null;
      resolve(val);
    };
    $("#prompt-form").onsubmit = (e) => {
      e.preventDefault();
      cleanup(input.value.trim());
    };
    $("#prompt-cancel").onclick = () => cleanup(null);
    $("#prompt-close").onclick = () => cleanup(null);
  });
}

function formatTime(sec) {
  if (!sec || !isFinite(sec)) return "0:00";
  const s = Math.floor(sec);
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const r = s % 60;
  return h > 0
    ? `${h}:${String(m).padStart(2, "0")}:${String(r).padStart(2, "0")}`
    : `${m}:${String(r).padStart(2, "0")}`;
}

function findSubtitleFor(videoItem) {
  const base = videoItem.name.replace(/\.[^.]+$/, "").toLowerCase();
  return state.files.find((f) => {
    if (f.isFolder || f.id === videoItem.id) return false;
    const lower = f.name.toLowerCase();
    if (!lower.endsWith(".srt") && !lower.endsWith(".vtt")) return false;
    return (
      lower.replace(/\.[^.]+$/, "") === base || lower.startsWith(base + ".")
    );
  });
}

function resetCinemaIdle() {
  const modal = $("#preview-modal");
  modal.classList.remove("idle-ui");
  clearTimeout(state.preview.idleTimer);
  const cur = state.preview.list[state.preview.index];
  if (cur && cur.category === "video") {
    state.preview.idleTimer = setTimeout(() => {
      if (state.preview.open) modal.classList.add("idle-ui");
    }, 3000);
  }
}

let suppressHistoryPush = false;

function pushNavState(extra = {}) {
  if (suppressHistoryPush) return;
  try {
    history.pushState(
      {
        vd: true,
        view: state.view,
        breadcrumbs: state.breadcrumbs.map((b) => ({ ...b })),
        ...extra,
      },
      "",
    );
  } catch {}
}

async function openPreview(item) {
  const playable = state.files.filter((f) => !f.isFolder);
  const idx = playable.findIndex((f) => f.id === item.id);
  state.preview.list = idx >= 0 ? playable : [item];
  state.preview.index = idx >= 0 ? idx : 0;
  state.preview.open = true;
  pushNavState({ preview: true });
  await renderPreviewAt(state.preview.index);
}

let mpegtsLoader = null;
function loadMpegts() {
  if (window.mpegts) return Promise.resolve(window.mpegts);
  if (mpegtsLoader) return mpegtsLoader;
  mpegtsLoader = new Promise((resolve, reject) => {
    const s = document.createElement("script");
    s.src = "https://cdn.jsdelivr.net/npm/mpegts.js@1.7.3/dist/mpegts.min.js";
    s.onload = () =>
      window.mpegts
        ? resolve(window.mpegts)
        : reject(new Error("mpegts.js failed to load"));
    s.onerror = () => reject(new Error("Failed to load mpegts.js player"));
    document.head.appendChild(s);
  });
  return mpegtsLoader;
}

function destroyTsPlayer() {
  if (state.preview.tsPlayer) {
    try {
      state.preview.tsPlayer.pause();
      state.preview.tsPlayer.unload();
      state.preview.tsPlayer.detachMediaElement();
      state.preview.tsPlayer.destroy();
    } catch {}
    state.preview.tsPlayer = null;
  }
}

async function renderPreviewAt(index) {
  destroyTsPlayer();
  const list = state.preview.list;
  if (!list.length) return;
  const i = ((index % list.length) + list.length) % list.length;
  state.preview.index = i;
  const item = list[i];

  const modal = $("#preview-modal");
  const body = $("#preview-body");
  const url = api.streamUrl(item.id, false);
  const dlUrl = api.streamUrl(item.id, true);

  $("#preview-title").textContent = item.name;
  $("#preview-counter").textContent =
    list.length > 1 ? `(${i + 1} / ${list.length})` : "";
  $("#preview-download").href = dlUrl;

  const isVideo = item.category === "video";
  const isAudio = item.category === "audio";
  const isText = item.category === "text";
  $("#preview-speed").classList.toggle("hidden", !isVideo && !isAudio);
  $("#preview-speed").value = "1";
  $("#preview-edit").classList.toggle("hidden", !isText);
  $("#preview-save").classList.add("hidden");
  $("#preview-pip").classList.toggle(
    "hidden",
    !isVideo || !document.pictureInPictureEnabled,
  );
  $("#preview-fs").classList.toggle(
    "hidden",
    !isVideo && item.category !== "image",
  );
  $("#preview-prev").classList.toggle("hidden", list.length <= 1);
  $("#preview-next").classList.toggle("hidden", list.length <= 1);
  $("#cinema-hint").classList.toggle("hidden", !isVideo);

  body.innerHTML = "";

  if (isVideo) {
    const sub = findSubtitleFor(item);
    const trackHTML = sub
      ? `<track kind="subtitles" label="Subtitles" src="${api.subtitleUrl(sub.id)}" default />`
      : "";
    const isTS = /\.(ts|m2ts|mts)$/i.test(item.name);
    body.innerHTML = `<video id="cinema-video" controls autoplay playsinline crossorigin="anonymous" ${isTS ? "" : `src="${url}"`}>${trackHTML}</video>`;
    const video = $("#cinema-video");

    if (isTS) {
      try {
        const mpegts = await loadMpegts();
        if (mpegts.isSupported()) {
          const player = mpegts.createPlayer(
            { type: "mpegts", isLive: false, url },
            { enableWorker: true, lazyLoadMaxDuration: 180, seekType: "range" },
          );
          player.attachMediaElement(video);
          player.load();
          video.play().catch(() => {});
          state.preview.tsPlayer = player;
        } else if (video.canPlayType("application/vnd.apple.mpegurl")) {
          video.src = `/api/hls/${encodeURIComponent(item.id)}/index.m3u8`;
          video.play().catch(() => {});
        } else {
          toast(
            "This browser cannot play MPEG-TS (.ts) natively; use Download.",
            true,
          );
        }
      } catch (err) {
        if (video.canPlayType("application/vnd.apple.mpegurl")) {
          video.src = `/api/hls/${encodeURIComponent(item.id)}/index.m3u8`;
          video.play().catch(() => {});
        } else {
          toast(`MPEG-TS player error: ${err.message}`, true);
        }
      }
    }

    // Resume playback from saved timestamp
    const posKey = `vd_pos_${item.id}`;
    const savedPos = parseFloat(localStorage.getItem(posKey) || "0");
    video.addEventListener("loadedmetadata", () => {
      if (savedPos > 5 && video.duration && savedPos < video.duration * 0.95) {
        video.currentTime = savedPos;
        toast(`Resumed at ${formatTime(savedPos)}`);
      }
    });
    let lastSave = 0;
    video.addEventListener("timeupdate", () => {
      const now = Date.now();
      if (now - lastSave > 3000) {
        lastSave = now;
        if (
          video.duration &&
          video.currentTime > 5 &&
          video.currentTime < video.duration * 0.95
        ) {
          localStorage.setItem(posKey, String(Math.floor(video.currentTime)));
        } else if (
          video.duration &&
          video.currentTime >= video.duration * 0.95
        ) {
          localStorage.removeItem(posKey);
        }
      }
    });
    video.addEventListener("ended", () => {
      localStorage.removeItem(posKey);
      if (state.preview.list.length > 1)
        renderPreviewAt(state.preview.index + 1);
    });
  } else if (isAudio) {
    body.innerHTML = `
      <div style="text-align:center;width:100%;max-width:560px;padding:32px 16px;">
        <div style="font-size:76px;margin-bottom:20px;">🎵</div>
        <div style="font-size:17px;font-weight:600;margin-bottom:20px;word-break:break-word;">${esc(item.name)}</div>
        <audio id="cinema-audio" controls autoplay src="${url}"></audio>
      </div>`;
    const audio = $("#cinema-audio");
    audio.addEventListener("ended", () => {
      if (state.preview.list.length > 1)
        renderPreviewAt(state.preview.index + 1);
    });
  } else if (item.category === "image") {
    body.innerHTML = `<img id="cinema-img" src="${url}" alt="${esc(item.name)}" />`;
    $("#cinema-img").onclick = (e) => e.target.classList.toggle("zoomed");
  } else if (item.category === "pdf") {
    body.innerHTML = `<iframe src="${url}"></iframe>`;
  } else if (item.category === "text") {
    body.innerHTML = `<pre id="cinema-text" class="preview-text">Loading decrypted text...</pre>`;
    state.preview.rawText = "";
    try {
      const res = await fetch(url);
      const txt = await res.text();
      state.preview.rawText = txt;
      const pre = $("#cinema-text");
      if (pre) pre.textContent = txt.slice(0, 300000);
    } catch (err) {
      const pre = $("#cinema-text");
      if (pre) pre.textContent = `Failed to load: ${err.message}`;
    }
  } else {
    body.innerHTML = `
      <div style="text-align:center;padding:36px;">
        <div style="font-size:56px;margin-bottom:12px;">📦</div>
        <div style="margin-bottom:16px;color:var(--text-muted);">No inline preview for this file type (${formatBytes(item.size)}).</div>
        <a class="btn btn-primary" href="${dlUrl}" download>⬇️ Download Decrypted File</a>
      </div>`;
  }

  // Mobile PWA lock-screen media controls
  if ("mediaSession" in navigator && (isVideo || isAudio)) {
    navigator.mediaSession.metadata = new MediaMetadata({
      title: item.name,
      artist: "VaultDrive (Encrypted)",
    });
    navigator.mediaSession.setActionHandler("previoustrack", () =>
      renderPreviewAt(state.preview.index - 1),
    );
    navigator.mediaSession.setActionHandler("nexttrack", () =>
      renderPreviewAt(state.preview.index + 1),
    );
  }

  modal.classList.remove("hidden");
  resetCinemaIdle();
}

function closePreview(fromPopstate = false) {
  if (!state.preview.open) return;
  destroyTsPlayer();
  state.preview.open = false;
  clearTimeout(state.preview.idleTimer);
  if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
  const modal = $("#preview-modal");
  modal.classList.add("hidden");
  modal.classList.remove("idle-ui");
  $("#preview-body").innerHTML = "";
  if (!fromPopstate && history.state?.preview) {
    suppressHistoryPush = true;
    history.back();
    setTimeout(() => {
      suppressHistoryPush = false;
    }, 100);
  }
}

// --- Core state & navigation ---

async function refreshStatus() {
  try {
    state.status = await api.getStatus();
    state.migration = state.status.migration;
    state.favoriteIds = new Set(state.status.favoriteIds || []);
    if (state.breadcrumbs.length === 1) {
      state.breadcrumbs[0].name =
        state.status.driveRootFolderName || "VaultDrive";
    }
    updateChrome();
    await renderView();
  } catch (err) {
    mainEl.innerHTML = `<div class="card setup-wrap"><h2>Connection Error</h2><p class="muted">${esc(err.message)}</p></div>`;
  }
}

function updateChrome() {
  const st = state.status;
  if (!st) return;

  // Vault pill
  const pill = $("#vault-pill");
  const pillText = $("#vault-pill-text");
  const lockBtn = $("#btn-lock-sidebar");
  if (st.vaultUnlocked) {
    pill.className = "vault-pill unlocked";
    pillText.textContent = "Vault Unlocked (E2E)";
    lockBtn.classList.remove("hidden");
  } else {
    pill.className = "vault-pill locked";
    pillText.textContent = "Vault Locked";
    lockBtn.classList.add("hidden");
  }

  // Quota & User
  if (st.driveAbout) {
    $("#user-chip").classList.remove("hidden");
    $("#user-email").textContent = st.driveAbout.email;
    const quotaBox = $("#quota-box");
    quotaBox.classList.remove("hidden");
    const pct =
      st.driveAbout.storageLimit > 0
        ? Math.min(
            100,
            Math.round(
              (st.driveAbout.storageUsage / st.driveAbout.storageLimit) * 100,
            ),
          )
        : 0;
    $("#quota-text").textContent =
      `${formatBytes(st.driveAbout.storageUsage)} / ${formatBytes(st.driveAbout.storageLimit)}`;
    $("#quota-bar").style.width = `${pct}%`;
  } else {
    $("#user-chip").classList.add("hidden");
    $("#quota-box").classList.add("hidden");
  }

  // Live migration badge
  const isRunning = state.migration && state.migration.state === "running";
  $("#nav-migrate-badge").classList.toggle("hidden", !isRunning);

  // Search bar visibility
  const fileViews = new Set([
    "drive",
    "favorites",
    "recent",
    "videos",
    "photos",
    "audio",
  ]);
  const showSearch =
    fileViews.has(state.view) && st.googleConnected && st.vaultUnlocked;
  $("#search-wrap").classList.toggle("hidden", !showSearch);

  // Active nav
  document.querySelectorAll(".nav-item").forEach((btn) => {
    btn.classList.toggle("active", btn.dataset.view === state.view);
  });

  const titles = {
    drive: "Cloud Drive",
    favorites: "Favorites",
    recent: "Recent Files",
    videos: "Videos",
    photos: "Photos",
    audio: "Audio",
    trash: "Rubbish Bin",
    insights: "Storage & Duplicates",
    migrate: "MEGA → Google Drive Migrator",
    settings: "Vault & Settings",
  };
  $("#page-title").textContent = titles[state.view] || "VaultDrive";
}

async function renderView() {
  const st = state.status;
  if (!st) return;

  if (state.view === "settings") {
    renderSettings();
    return;
  }

  // Onboarding gates for Drive & Migrate
  if (!st.googleConfigured) {
    renderGoogleSetup();
    return;
  }
  if (!st.googleConnected) {
    renderGoogleConnect();
    return;
  }
  if (!st.vaultUnlocked) {
    renderVaultUnlock();
    return;
  }

  if (state.view === "migrate") {
    await renderMigrateHub();
    return;
  }
  if (state.view === "trash") {
    await loadAndRenderTrash();
    return;
  }
  if (state.view === "insights") {
    await loadAndRenderInsights();
    return;
  }

  await loadAndRenderDrive();
}

// --- Onboarding Screens ---

function renderGoogleSetup() {
  const st = state.status;
  mainEl.innerHTML = `
    <div class="card setup-wrap">
      <h2>Step 1 · Configure Google Drive OAuth</h2>
      <p class="muted">
        Create an OAuth 2.0 Web Application credential in Google Cloud Console (with the <b>Google Drive API</b> enabled),
        add the redirect URI below, and paste your Client ID &amp; Secret. (You can also pass <code>GOOGLE_CLIENT_ID</code> and <code>GOOGLE_CLIENT_SECRET</code> via container env vars.)
      </p>
      <div class="field">
        <label>Authorized Redirect URI (copy into Google Cloud Console)</label>
        <div class="code-box">${esc(st.googleRedirectUri)}</div>
      </div>
      <form id="google-cfg-form">
        <div class="field">
          <label>Google Client ID</label>
          <input class="input" name="clientId" placeholder="1234567890-xxxx.apps.googleusercontent.com" required />
        </div>
        <div class="field">
          <label>Google Client Secret</label>
          <input class="input" name="clientSecret" type="password" placeholder="GOCSPX-..." required />
        </div>
        <div class="field">
          <label>Google Drive Vault Folder Name</label>
          <input class="input" name="rootFolder" value="${esc(st.driveRootFolderName || "VaultDrive")}" required />
        </div>
        <button type="submit" class="btn btn-primary full-width">Save &amp; Continue</button>
      </form>
    </div>
  `;
  $("#google-cfg-form").onsubmit = async (e) => {
    e.preventDefault();
    const fd = new FormData(e.target);
    try {
      await api.saveGoogleConfig(
        fd.get("clientId"),
        fd.get("clientSecret"),
        fd.get("rootFolder"),
      );
      toast("Google OAuth credentials saved");
      await refreshStatus();
    } catch (err) {
      toast(err.message, true);
    }
  };
}

function renderGoogleConnect() {
  mainEl.innerHTML = `
    <div class="card setup-wrap" style="text-align:center;">
      <div style="font-size:48px;margin-bottom:12px;">☁️</div>
      <h2>Step 2 · Connect Google Drive</h2>
      <p class="muted">
        Sign in with Google so VaultDrive can store and stream your encrypted files inside your
        <b>${esc(state.status.driveRootFolderName)}</b> folder.
      </p>
      <a href="/api/auth/google/start" class="btn btn-primary full-width" style="margin-bottom:10px;">
        Sign in with Google Drive
      </a>
      <button id="btn-reconfig-google" class="btn btn-ghost btn-sm">Change OAuth Credentials</button>
    </div>
  `;
  $("#btn-reconfig-google").onclick = renderGoogleSetup;
}

function renderVaultUnlock() {
  const isNew = !state.status.vaultInitialized;
  mainEl.innerHTML = `
    <div class="card setup-wrap">
      <div style="font-size:40px;margin-bottom:8px;">🔐</div>
      <h2>${isNew ? "Step 3 · Create Your Encrypted Vault" : "Unlock Your Vault"}</h2>
      <p class="muted">
        ${
          isNew
            ? "Choose a strong master passphrase. All files are encrypted with <b>rclone-compatible</b> NaCl SecretBox (64 KiB seekable chunks) before hitting Google Drive. Your passphrase is <b>never</b> saved to disk."
            : "Enter your master passphrase to unlock your encrypted Google Drive vault in memory."
        }
      </p>
      <form id="unlock-form" method="post" action="/api/vault/unlock" autocomplete="on">
        <div class="field">
          <label for="vd-username">Vault Account</label>
          <input id="vd-username" class="input" name="username" type="text" value="vaultdrive" autocomplete="username" readonly style="color:var(--text-muted);" />
        </div>
        <div class="field">
          <label for="vd-password">Master Passphrase</label>
          <input id="vd-password" class="input" name="password" type="password" autocomplete="${isNew ? "new-password" : "current-password"}" required autofocus />
        </div>
        <details style="margin-bottom:14px;">
          <summary style="cursor:pointer;font-size:12px;color:var(--text-muted);">Advanced: Optional Salt (rclone password2)</summary>
          <div class="field" style="margin-top:8px;margin-bottom:0;">
            <input class="input" name="salt" type="text" autocomplete="off" placeholder="Leave blank if unused" />
          </div>
        </details>
        ${
          isNew
            ? `
        <div class="field">
          <label>Filename Encryption</label>
          <select class="input" name="nameMode">
            <option value="standard" selected>Standard (rclone EME-AES — hides file &amp; folder names)</option>
            <option value="off">Off (encrypt file contents only, keep filenames visible)</option>
          </select>
        </div>`
            : ""
        }
        <button type="submit" class="btn btn-primary full-width">
          ${isNew ? "Create & Unlock Vault" : "Unlock Vault"}
        </button>
      </form>
    </div>
  `;
  $("#unlock-form").onsubmit = async (e) => {
    e.preventDefault();
    const fd = new FormData(e.target);
    const password = String(fd.get("password") || "");
    const username = String(fd.get("username") || "vaultdrive");
    try {
      await api.unlockVault(
        password,
        fd.get("salt") || "",
        fd.get("nameMode") || "",
      );
      // Prompt Chromium / Brave Android / Chrome Password Manager to save the vault passphrase
      if (window.PasswordCredential && navigator.credentials?.store) {
        try {
          const cred = new window.PasswordCredential({
            id: username,
            name: "VaultDrive",
            password,
          });
          await navigator.credentials.store(cred);
        } catch {}
      }
      toast("Vault unlocked");
      await refreshStatus();
    } catch (err) {
      toast(err.message, true);
    }
  };
}

// --- Cloud Drive & Media Views ---

function sortItems(items) {
  const mode = state.sortBy || "name-asc";
  return [...items].sort((a, b) => {
    if (a.isFolder !== b.isFolder) return a.isFolder ? -1 : 1;
    switch (mode) {
      case "name-desc":
        return b.name.toLowerCase().localeCompare(a.name.toLowerCase());
      case "date-desc":
        return (b.modifiedTime || "").localeCompare(a.modifiedTime || "");
      case "date-asc":
        return (a.modifiedTime || "").localeCompare(b.modifiedTime || "");
      case "size-desc":
        return (b.size || 0) - (a.size || 0);
      case "size-asc":
        return (a.size || 0) - (b.size || 0);
      default:
        return a.name.toLowerCase().localeCompare(b.name.toLowerCase());
    }
  });
}

async function loadAndRenderDrive(forceRefresh = false) {
  const isGlobalSearch = state.search.trim().length > 0;
  const isFavoritesView = state.view === "favorites" && !isGlobalSearch;
  const isFolderView = state.view === "drive" && !isGlobalSearch;
  const current = state.breadcrumbs[state.breadcrumbs.length - 1];
  state.selectedIds.clear();
  mainEl.innerHTML = `<div class="center-loading">${isGlobalSearch ? "Searching entire encrypted vault..." : `Loading ${isFolderView ? "folder" : state.view}...`}</div>`;
  try {
    let res;
    if (isFavoritesView) {
      res = await api.listFavorites();
    } else if (isFolderView) {
      res = await api.listFiles(current.id, "");
    } else {
      res = await api.listFiles(
        "",
        state.search.trim(),
        state.view,
        isGlobalSearch,
        forceRefresh,
      );
    }
    if (isFolderView && current.id === "root") current.id = res.parentId;
    state.files = sortItems(res.items || []);
    renderDriveUI();
  } catch (err) {
    mainEl.innerHTML = `<div class="card setup-wrap"><h2>Failed to load Drive</h2><p class="muted">${esc(err.message)}</p></div>`;
  }
}

function renderThumbHTML(item) {
  // Lazy-load decrypted image thumbnails in grid view for images <= 15 MB
  if (
    !item.isFolder &&
    item.category === "image" &&
    item.encrypted &&
    item.size > 0 &&
    item.size <= 15 * 1024 * 1024
  ) {
    return `<img loading="lazy" src="${api.streamUrl(item.id, false)}" alt="${esc(item.name)}" />`;
  }
  // Video cards: show cached first-frame thumbnail or lazy-capture placeholder + play badge
  if (!item.isFolder && item.category === "video" && item.encrypted) {
    const cached = videoThumbCache.get(item.id);
    if (cached && cached !== "fail") {
      return `<img src="${cached}" alt="${esc(item.name)}" /><span class="play-badge">▶</span>`;
    }
    const nativeCapable = /\.(mp4|m4v|webm|mov)$/i.test(item.name);
    if (nativeCapable && cached !== "fail") {
      return `<span class="vthumb-slot" data-vthumb="${esc(item.id)}">🎬</span><span class="play-badge">▶</span>`;
    }
    return `🎬<span class="play-badge">▶</span>`;
  }
  return iconFor(item);
}

function scheduleVideoThumbnails() {
  if (thumbObserver) thumbObserver.disconnect();
  const slots = mainEl.querySelectorAll("[data-vthumb]");
  if (!slots.length) return;

  thumbObserver = new IntersectionObserver(
    (entries) => {
      for (const entry of entries) {
        if (!entry.isIntersecting) continue;
        const el = entry.target;
        thumbObserver.unobserve(el);
        const id = el.dataset.vthumb;
        if (!id || videoThumbCache.has(id)) continue;
        thumbQueue.push({ id, el });
        pumpThumbQueue();
      }
    },
    { rootMargin: "120px" },
  );

  slots.forEach((s) => thumbObserver.observe(s));
}

function pumpThumbQueue() {
  while (activeThumbJobs < 2 && thumbQueue.length > 0) {
    const job = thumbQueue.shift();
    if (!job || videoThumbCache.has(job.id) || !job.el.isConnected) continue;
    activeThumbJobs++;
    captureVideoFrame(job.id)
      .then((dataUrl) => {
        videoThumbCache.set(job.id, dataUrl || "fail");
        if (dataUrl && job.el.isConnected && job.el.parentElement) {
          const img = document.createElement("img");
          img.src = dataUrl;
          job.el.replaceWith(img);
        }
      })
      .catch(() => videoThumbCache.set(job.id, "fail"))
      .finally(() => {
        activeThumbJobs--;
        pumpThumbQueue();
      });
  }
}

function captureVideoFrame(fileId) {
  return new Promise((resolve) => {
    const v = document.createElement("video");
    v.muted = true;
    v.playsInline = true;
    v.preload = "metadata";
    v.crossOrigin = "anonymous";
    let done = false;
    const finish = (url) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      v.pause();
      v.removeAttribute("src");
      v.load();
      resolve(url);
    };
    const timer = setTimeout(() => finish(null), 10000);
    v.onloadedmetadata = () => {
      try {
        v.currentTime = Math.min(2, (v.duration || 2) * 0.1);
      } catch {
        finish(null);
      }
    };
    v.onseeked = () => {
      try {
        const w = 320;
        const h =
          Math.max(
            120,
            Math.round((v.videoHeight / (v.videoWidth || 1)) * w),
          ) || 180;
        const c = document.createElement("canvas");
        c.width = w;
        c.height = h;
        c.getContext("2d").drawImage(v, 0, 0, w, h);
        finish(c.toDataURL("image/jpeg", 0.72));
      } catch {
        finish(null);
      }
    };
    v.onerror = () => finish(null);
    v.src = api.streamUrl(fileId, false);
  });
}

function renderDriveUI() {
  const isGlobalSearch = state.search.trim().length > 0;
  const isFolderView = state.view === "drive" && !isGlobalSearch;
  const crumbsHTML = isGlobalSearch
    ? `<span class="crumb current">🔍 ${state.files.length} match(es) for "${esc(state.search.trim())}" across entire vault</span>`
    : isFolderView
      ? state.breadcrumbs
          .map((c, idx) => {
            const isLast = idx === state.breadcrumbs.length - 1;
            return `${idx > 0 ? '<span class="crumb-sep">/</span>' : ""}
              <button class="crumb ${isLast ? "current" : ""}" data-crumb-idx="${idx}" data-crumb-id="${esc(c.id)}">${esc(c.name)}</button>`;
          })
          .join("")
      : `<span class="crumb current">${esc(state.files.length)} item(s) across your vault</span>`;

  const uploadBanner = state.uploading
    ? `<div class="upload-banner">
        <div style="display:flex;justify-content:space-between;margin-bottom:6px;">
          <span>🔒 Encrypting &amp; uploading ${state.uploading.count} file(s)...</span>
          <b>${state.uploading.percent}%</b>
        </div>
        <div class="progress-track"><div class="progress-fill" style="width:${state.uploading.percent}%"></div></div>
      </div>`
    : "";

  const bulkBar =
    state.selectedIds.size > 0
      ? `<div class="bulk-bar">
        <span><b>${state.selectedIds.size}</b> item(s) selected ${isFolderView ? "· Drag onto any folder to move" : ""}</span>
        <div style="display:flex;gap:8px;flex-wrap:wrap;">
          <button id="btn-bulk-zip" class="btn btn-secondary btn-sm">⬇️ Download ZIP</button>
          <button id="btn-bulk-trash" class="btn btn-danger btn-sm">🗑️ Move to Trash</button>
          <button id="btn-bulk-clear" class="btn btn-ghost btn-sm">Clear</button>
        </div>
      </div>`
      : "";

  let bodyHTML = "";
  if (state.files.length === 0) {
    bodyHTML = `
      <div class="empty-state">
        <div class="empty-icon">🔒☁️</div>
        <div style="font-size:16px;font-weight:600;color:var(--text);margin-bottom:6px;">No encrypted items here yet</div>
        <div style="font-size:13px;margin-bottom:18px;">Drag &amp; drop files or entire folders here, upload from your device, or import via rclone / MEGA.</div>
        ${isFolderView ? `<button id="btn-empty-migrate" class="btn btn-primary btn-sm">⚡ Open MEGA Migrator</button>` : ""}
      </div>`;
  } else if (state.layout === "grid") {
    bodyHTML = `<div class="file-grid">
      ${state.files
        .map((item) => {
          const sel = state.selectedIds.has(item.id);
          return `
        <div class="file-card ${sel ? "selected" : ""}" data-id="${esc(item.id)}" data-folder="${item.isFolder ? "1" : "0"}" draggable="${isFolderView ? "true" : "false"}">
          <input type="checkbox" class="card-check" data-sel="${esc(item.id)}" ${sel ? "checked" : ""} />
          <div class="file-thumb">${renderThumbHTML(item)}</div>
          <div class="file-name" title="${esc(item.name)}">${esc(item.name)}</div>
          ${item.path ? `<div class="file-path-tag" title="${esc(item.path)}">📁 ${esc(item.path)}</div>` : ""}
          <div class="file-meta">
            <span>${item.isFolder ? "Folder" : formatBytes(item.size)}</span>
            <span>
              <button class="star-btn ${state.favoriteIds.has(item.id) ? "starred" : ""}" data-star="${esc(item.id)}" title="Favorite">${state.favoriteIds.has(item.id) ? "★" : "☆"}</button>
              ${item.encrypted ? "🔒" : "⚠️"}
            </span>
          </div>
          <div class="file-actions">
            ${!item.isFolder ? `<button class="mini-btn" data-act="share" data-id="${esc(item.id)}" title="Share">🔗</button>` : ""}
            ${!item.isFolder ? `<button class="mini-btn" data-act="download" data-id="${esc(item.id)}" title="Download">⬇️</button>` : ""}
            <button class="mini-btn" data-act="rename" data-id="${esc(item.id)}" title="Rename">✏️</button>
            <button class="mini-btn del" data-act="delete" data-id="${esc(item.id)}" title="Trash">🗑️</button>
          </div>
        </div>`;
        })
        .join("")}
    </div>`;
  } else {
    bodyHTML = `
      <table class="file-table">
        <thead>
          <tr><th style="width:34px;"></th><th>Name</th><th>Size</th><th>Modified</th><th style="width:140px;">Actions</th></tr>
        </thead>
        <tbody>
          ${state.files
            .map((item) => {
              const sel = state.selectedIds.has(item.id);
              return `
            <tr class="${sel ? "selected" : ""}" data-id="${esc(item.id)}" data-folder="${item.isFolder ? "1" : "0"}" draggable="${isFolderView ? "true" : "false"}">
              <td><input type="checkbox" data-sel="${esc(item.id)}" ${sel ? "checked" : ""} /></td>
              <td>
                <button class="star-btn ${state.favoriteIds.has(item.id) ? "starred" : ""}" data-star="${esc(item.id)}" title="Favorite">${state.favoriteIds.has(item.id) ? "★" : "☆"}</button>
                <span style="margin-right:8px;">${iconFor(item)}</span><b>${esc(item.name)}</b> ${item.encrypted ? "🔒" : ""}
                ${item.path ? `<div class="file-path-tag">📁 ${esc(item.path)}</div>` : ""}
              </td>
              <td>${item.isFolder ? "—" : formatBytes(item.size)}</td>
              <td>${formatDate(item.modifiedTime)}</td>
              <td>
                ${!item.isFolder ? `<button class="mini-btn" data-act="share" data-id="${esc(item.id)}" style="width:auto;padding:4px 8px;" title="Share">🔗</button>` : ""}
                ${!item.isFolder ? `<button class="mini-btn" data-act="download" data-id="${esc(item.id)}" style="width:auto;padding:4px 8px;">⬇️</button>` : ""}
                <button class="mini-btn" data-act="rename" data-id="${esc(item.id)}" style="width:auto;padding:4px 8px;">✏️</button>
                <button class="mini-btn del" data-act="delete" data-id="${esc(item.id)}" style="width:auto;padding:4px 8px;">🗑️</button>
              </td>
            </tr>`;
            })
            .join("")}
        </tbody>
      </table>`;
  }

  mainEl.innerHTML = `
    <div class="toolbar">
      <div class="breadcrumbs">${crumbsHTML}</div>
      <div class="toolbar-actions">
        ${
          isFolderView
            ? `
          <input id="file-picker" type="file" multiple class="hidden" />
          <input id="folder-picker" type="file" webkitdirectory directory multiple class="hidden" />
          <button id="btn-upload" class="btn btn-primary btn-sm">⬆️ Upload</button>
          <button id="btn-upload-folder" class="btn btn-secondary btn-sm">📂 Upload Folder</button>
          <button id="btn-mkdir" class="btn btn-secondary btn-sm">📁 New Folder</button>
        `
            : ""
        }
        <select id="sort-select" class="cinema-select" title="Sort order">
          <option value="name-asc" ${state.sortBy === "name-asc" ? "selected" : ""}>Name A–Z</option>
          <option value="name-desc" ${state.sortBy === "name-desc" ? "selected" : ""}>Name Z–A</option>
          <option value="date-desc" ${state.sortBy === "date-desc" ? "selected" : ""}>Newest first</option>
          <option value="date-asc" ${state.sortBy === "date-asc" ? "selected" : ""}>Oldest first</option>
          <option value="size-desc" ${state.sortBy === "size-desc" ? "selected" : ""}>Largest first</option>
          <option value="size-asc" ${state.sortBy === "size-asc" ? "selected" : ""}>Smallest first</option>
        </select>
        <button id="btn-layout" class="btn btn-ghost btn-sm">${state.layout === "grid" ? "☰ List" : "⊞ Grid"}</button>
        <button id="btn-refresh" class="btn btn-ghost btn-sm">↻</button>
      </div>
    </div>
    ${uploadBanner}
    ${bulkBar}
    ${bodyHTML}
  `;

  if (state.layout === "grid") {
    scheduleVideoThumbnails();
  }

  // Sort selector
  $("#sort-select").onchange = (e) => {
    state.sortBy = e.target.value;
    localStorage.setItem("vd_sort", state.sortBy);
    state.files = sortItems(state.files);
    renderDriveUI();
  };

  // Wire breadcrumbs (click + drop-to-move onto parent folder!)
  mainEl.querySelectorAll("[data-crumb-idx]").forEach((btn) => {
    const idx = Number(btn.dataset.crumbIdx);
    const destId = btn.dataset.crumbId;
    btn.onclick = () => {
      state.breadcrumbs = state.breadcrumbs.slice(0, idx + 1);
      pushNavState();
      loadAndRenderDrive();
    };
    if (idx < state.breadcrumbs.length - 1) {
      btn.ondragover = (e) => {
        if (e.dataTransfer.types.includes("application/x-vaultdrive-move")) {
          e.preventDefault();
          btn.classList.add("folder-drop-hover");
        }
      };
      btn.ondragleave = () => btn.classList.remove("folder-drop-hover");
      btn.ondrop = async (e) => {
        const raw = e.dataTransfer.getData("application/x-vaultdrive-move");
        if (!raw) return;
        e.preventDefault();
        btn.classList.remove("folder-drop-hover");
        await handleMoveItems(JSON.parse(raw), destId, btn.textContent);
      };
    }
  });

  if (isFolderView) {
    $("#btn-upload").onclick = () => $("#file-picker").click();
    $("#file-picker").onchange = (e) => handleUploadFiles(e.target.files);
    $("#btn-upload-folder").onclick = () => $("#folder-picker").click();
    $("#folder-picker").onchange = (e) =>
      handleUploadFolderTree(e.target.files);
    $("#btn-mkdir").onclick = async () => {
      const name = await openPrompt("New Encrypted Folder", "", "Create");
      if (!name) return;
      try {
        const parent = state.breadcrumbs[state.breadcrumbs.length - 1];
        await api.createFolder(parent.id, name);
        toast(`Created folder "${name}"`);
        loadAndRenderDrive();
      } catch (err) {
        toast(err.message, true);
      }
    };
  }
  $("#btn-layout").onclick = () => {
    state.layout = state.layout === "grid" ? "list" : "grid";
    localStorage.setItem("vd_layout", state.layout);
    renderDriveUI();
  };
  $("#btn-refresh").onclick = () => loadAndRenderDrive(true);
  const emptyMig = $("#btn-empty-migrate");
  if (emptyMig) emptyMig.onclick = () => switchView("migrate");

  // Bulk bar actions
  const bulkClear = $("#btn-bulk-clear");
  if (bulkClear)
    bulkClear.onclick = () => {
      state.selectedIds.clear();
      renderDriveUI();
    };
  const bulkZip = $("#btn-bulk-zip");
  if (bulkZip) {
    bulkZip.onclick = async () => {
      const ids = Array.from(state.selectedIds);
      bulkZip.disabled = true;
      bulkZip.textContent = "Streaming ZIP...";
      try {
        await api.downloadZip(ids);
        toast(`Downloaded ZIP (${ids.length} item(s))`);
      } catch (err) {
        toast(err.message, true);
      } finally {
        bulkZip.disabled = false;
        bulkZip.textContent = "⬇️ Download ZIP";
      }
    };
  }
  const bulkTrash = $("#btn-bulk-trash");
  if (bulkTrash) {
    bulkTrash.onclick = async () => {
      const ids = Array.from(state.selectedIds);
      if (!confirm(`Move ${ids.length} selected item(s) to Rubbish Bin?`))
        return;
      for (const id of ids) {
        await api.deleteFile(id).catch(() => {});
      }
      state.selectedIds.clear();
      toast(`Moved ${ids.length} item(s) to Rubbish Bin`);
      loadAndRenderDrive();
    };
  }

  // Selection checkboxes & Favorite stars
  mainEl.querySelectorAll("[data-star]").forEach((btn) => {
    btn.onclick = async (e) => {
      e.stopPropagation();
      const id = btn.dataset.star;
      try {
        if (state.favoriteIds.has(id)) {
          const res = await api.removeFavorite(id);
          state.favoriteIds = new Set(res.favoriteIds || []);
          toast("Removed from Favorites");
        } else {
          const res = await api.addFavorite(id);
          state.favoriteIds = new Set(res.favoriteIds || []);
          toast("Added to Favorites ⭐");
        }
        if (state.view === "favorites") await loadAndRenderDrive();
        else renderDriveUI();
      } catch (err) {
        toast(err.message, true);
      }
    };
  });
  mainEl.querySelectorAll("[data-sel]").forEach((chk) => {
    chk.onclick = (e) => {
      e.stopPropagation();
      if (chk.checked) state.selectedIds.add(chk.dataset.sel);
      else state.selectedIds.delete(chk.dataset.sel);
      renderDriveUI();
    };
  });

  // Wire file clicks, drag-to-move, & action buttons
  const byId = new Map(state.files.map((f) => [f.id, f]));
  mainEl.querySelectorAll("[data-act]").forEach((btn) => {
    btn.onclick = async (e) => {
      e.stopPropagation();
      const item = byId.get(btn.dataset.id);
      if (!item) return;
      const act = btn.dataset.act;
      if (act === "share") {
        openShareModal(item);
      } else if (act === "download") {
        window.location.href = api.streamUrl(item.id, true);
      } else if (act === "rename") {
        const next = await openPrompt("Rename", item.name, "Rename");
        if (!next || next === item.name) return;
        try {
          await api.renameFile(item.id, next);
          toast("Renamed");
          loadAndRenderDrive();
        } catch (err) {
          toast(err.message, true);
        }
      } else if (act === "delete") {
        if (!confirm(`Move "${item.name}" to Rubbish Bin?`)) return;
        try {
          await api.deleteFile(item.id);
          toast("Moved to Rubbish Bin");
          loadAndRenderDrive();
        } catch (err) {
          toast(err.message, true);
        }
      }
    };
  });

  mainEl.querySelectorAll(".file-card, .file-table tbody tr").forEach((row) => {
    const item = byId.get(row.dataset.id);
    if (!item) return;
    row.onclick = () => {
      if (item.isFolder) {
        if (state.view === "favorites") {
          state.view = "drive";
          state.breadcrumbs = [
            state.breadcrumbs[0],
            { id: item.id, name: item.name },
          ];
          updateChrome();
        } else {
          state.breadcrumbs.push({ id: item.id, name: item.name });
        }
        pushNavState();
        loadAndRenderDrive();
      } else {
        openPreview(item);
      }
    };
    if (isFolderView) {
      row.ondragstart = (e) => {
        const ids =
          state.selectedIds.has(item.id) && state.selectedIds.size > 0
            ? Array.from(state.selectedIds)
            : [item.id];
        e.dataTransfer.setData(
          "application/x-vaultdrive-move",
          JSON.stringify(ids),
        );
        e.dataTransfer.effectAllowed = "move";
      };
      if (item.isFolder) {
        row.ondragover = (e) => {
          if (e.dataTransfer.types.includes("application/x-vaultdrive-move")) {
            e.preventDefault();
            row.classList.add("folder-drop-hover");
          }
        };
        row.ondragleave = () => row.classList.remove("folder-drop-hover");
        row.ondrop = async (e) => {
          const raw = e.dataTransfer.getData("application/x-vaultdrive-move");
          if (!raw) return;
          e.preventDefault();
          e.stopPropagation();
          row.classList.remove("folder-drop-hover");
          await handleMoveItems(JSON.parse(raw), item.id, item.name);
        };
      }
    }
  });
}

async function handleMoveItems(ids, destFolderId, destName) {
  const toMove = ids.filter((id) => id !== destFolderId);
  if (!toMove.length) return;
  let moved = 0;
  for (const id of toMove) {
    try {
      await api.moveFile(id, destFolderId);
      moved++;
    } catch (err) {
      toast(err.message, true);
    }
  }
  if (moved > 0) {
    toast(`Moved ${moved} item(s) → ${destName}`);
    state.selectedIds.clear();
    await loadAndRenderDrive();
  }
}

// --- Rubbish Bin View ---

async function loadAndRenderTrash() {
  mainEl.innerHTML = `<div class="center-loading">Loading Rubbish Bin...</div>`;
  try {
    const res = await api.listTrash();
    const items = res.items || [];
    if (items.length === 0) {
      mainEl.innerHTML = `
        <div class="empty-state">
          <div class="empty-icon">🗑️</div>
          <div style="font-size:16px;font-weight:600;color:var(--text);margin-bottom:6px;">Rubbish Bin is empty</div>
          <div style="font-size:13px;">Deleted encrypted files appear here so you can restore or permanently remove them.</div>
        </div>`;
      return;
    }
    mainEl.innerHTML = `
      <div class="toolbar">
        <div class="breadcrumbs"><span class="crumb current">${items.length} trashed item(s)</span></div>
        <div class="toolbar-actions">
          <button id="btn-trash-refresh" class="btn btn-ghost btn-sm">↻ Refresh</button>
        </div>
      </div>
      <table class="file-table">
        <thead><tr><th>Name</th><th>Size</th><th>Modified</th><th style="width:210px;">Actions</th></tr></thead>
        <tbody>
          ${items
            .map(
              (item) => `
            <tr>
              <td><span style="margin-right:8px;">${iconFor(item)}</span><b>${esc(item.name)}</b></td>
              <td>${item.isFolder ? "Folder" : formatBytes(item.size)}</td>
              <td>${formatDate(item.modifiedTime)}</td>
              <td style="display:flex;gap:6px;">
                <button class="btn btn-secondary btn-sm" data-restore="${esc(item.id)}">↩️ Restore</button>
                <button class="btn btn-danger btn-sm" data-purge="${esc(item.id)}" data-name="${esc(item.name)}">Delete</button>
              </td>
            </tr>`,
            )
            .join("")}
        </tbody>
      </table>`;

    $("#btn-trash-refresh").onclick = loadAndRenderTrash;
    mainEl.querySelectorAll("[data-restore]").forEach((btn) => {
      btn.onclick = async () => {
        try {
          await api.restoreTrash(btn.dataset.restore);
          toast("Restored to Cloud Drive");
          loadAndRenderTrash();
        } catch (err) {
          toast(err.message, true);
        }
      };
    });
    mainEl.querySelectorAll("[data-purge]").forEach((btn) => {
      btn.onclick = async () => {
        if (
          !confirm(
            `Permanently delete "${btn.dataset.name}"? This cannot be undone.`,
          )
        )
          return;
        try {
          await api.deleteTrashPermanent(btn.dataset.purge);
          toast("Permanently deleted");
          loadAndRenderTrash();
        } catch (err) {
          toast(err.message, true);
        }
      };
    });
  } catch (err) {
    mainEl.innerHTML = `<div class="card setup-wrap"><h2>Failed to load Rubbish Bin</h2><p class="muted">${esc(err.message)}</p></div>`;
  }
}

// --- Storage Breakdown & Duplicate Finder ---

async function loadAndRenderInsights(forceRefresh = false) {
  mainEl.innerHTML = `<div class="center-loading">Scanning encrypted vault for storage stats &amp; duplicates...</div>`;
  try {
    const data = await api.getInsights(forceRefresh);
    const total = data.totalBytes || 1;
    const colors = {
      video: "#d9232e",
      image: "#3b82f6",
      audio: "#10b981",
      pdf: "#f59e0b",
      archive: "#8b5cf6",
      text: "#06b6d4",
      other: "#64748b",
    };

    const segs = (data.categories || [])
      .map((c) => {
        const pct = Math.max(1, (c.bytes / total) * 100);
        return `<div class="seg-slice" style="width:${pct}%;background:${colors[c.category] || "#64748b"};" title="${c.category}: ${formatBytes(c.bytes)}"></div>`;
      })
      .join("");

    const catCards = (data.categories || [])
      .map(
        (c) => `
        <div class="stat-tile">
          <div style="display:flex;align-items:center;gap:6px;margin-bottom:4px;">
            <span style="width:10px;height:10px;border-radius:50%;background:${colors[c.category] || "#64748b"};display:inline-block;"></span>
            <b style="text-transform:capitalize;font-size:13px;">${esc(c.category)}</b>
          </div>
          <div class="stat-val" style="font-size:16px;">${formatBytes(c.bytes)}</div>
          <div class="stat-lbl">${c.count} file(s)</div>
        </div>`,
      )
      .join("");

    const largestRows = (data.largest || [])
      .map(
        (it) => `
        <tr data-ins-id="${esc(it.id)}">
          <td>
            <span style="margin-right:6px;">${iconFor(it)}</span><b>${esc(it.name)}</b>
            ${it.path ? `<div class="file-path-tag">📁 ${esc(it.path)}</div>` : ""}
          </td>
          <td>${formatBytes(it.size)}</td>
          <td><button class="btn btn-danger btn-sm" data-ins-del="${esc(it.id)}" data-ins-name="${esc(it.name)}">🗑️ Trash</button></td>
        </tr>`,
      )
      .join("");

    const dupHTML =
      (data.duplicates || []).length === 0
        ? `<div class="empty-state" style="padding:32px;"><div style="font-size:28px;margin-bottom:6px;">✨</div>No duplicate files found!</div>`
        : (data.duplicates || [])
            .map(
              (grp) => `
          <div class="dup-card">
            <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:6px;">
              <b>${esc(grp.name)}</b>
              <span style="font-size:12px;color:var(--amber);">${grp.items.length} copies · ${formatBytes(grp.wastedBytes)} recoverable</span>
            </div>
            ${grp.items
              .map(
                (it, idx) => `
              <div class="dup-row">
                <span style="overflow:hidden;text-overflow:ellipsis;white-space:nowrap;">
                  ${idx === 0 ? "✅ " : "⚠️ "}📁 ${esc(it.path || "(Vault Root)")} · ${formatDate(it.modifiedTime)}
                </span>
                <button class="btn btn-danger btn-sm" data-ins-del="${esc(it.id)}" data-ins-name="${esc(it.name)}">Trash Copy</button>
              </div>`,
              )
              .join("")}
          </div>`,
            )
            .join("");

    mainEl.innerHTML = `
      <div class="card" style="margin-bottom:20px;">
        <div style="display:flex;justify-content:space-between;align-items:center;">
          <h2 style="margin:0;">Vault Storage Breakdown</h2>
          <button id="btn-ins-refresh" class="btn btn-ghost btn-sm">↻ Rescan</button>
        </div>
        <p class="muted" style="margin-top:6px;">
          <b>${data.totalFiles}</b> encrypted files across <b>${data.totalFolders}</b> folders · Total: <b>${formatBytes(data.totalBytes)}</b>
          ${data.totalWasted > 0 ? `· Potential duplicate savings: <b style="color:var(--amber);">${formatBytes(data.totalWasted)}</b>` : ""}
        </p>
        <div class="seg-bar">${segs}</div>
        <div class="stat-row" style="grid-template-columns:repeat(auto-fill,minmax(140px,1fr));margin-bottom:0;">${catCards}</div>
      </div>

      <div class="migrate-grid">
        <div class="card">
          <h2 style="font-size:17px;">Duplicate Finder</h2>
          <p class="muted" style="font-size:12px;">Files with the same decrypted name and exact size across your vault.</p>
          ${dupHTML}
        </div>
        <div class="card">
          <h2 style="font-size:17px;">Largest Files</h2>
          <p class="muted" style="font-size:12px;">Click any file to stream/preview or move to Rubbish Bin.</p>
          <table class="file-table">
            <thead><tr><th>File</th><th>Size</th><th style="width:90px;">Action</th></tr></thead>
            <tbody>${largestRows || '<tr><td colspan="3" style="text-align:center;color:var(--text-muted);">No files yet</td></tr>'}</tbody>
          </table>
        </div>
      </div>
    `;

    $("#btn-ins-refresh").onclick = () => loadAndRenderInsights(true);
    const byId = new Map((data.largest || []).map((f) => [f.id, f]));
    mainEl.querySelectorAll("[data-ins-id]").forEach((row) => {
      row.onclick = () => {
        const it = byId.get(row.dataset.insId);
        if (it) {
          state.files = data.largest || [];
          openPreview(it);
        }
      };
    });
    mainEl.querySelectorAll("[data-ins-del]").forEach((btn) => {
      btn.onclick = async (e) => {
        e.stopPropagation();
        if (!confirm(`Move "${btn.dataset.insName}" to Rubbish Bin?`)) return;
        try {
          await api.deleteFile(btn.dataset.insDel);
          toast("Moved to Rubbish Bin");
          loadAndRenderInsights();
        } catch (err) {
          toast(err.message, true);
        }
      };
    });
  } catch (err) {
    mainEl.innerHTML = `<div class="card setup-wrap"><h2>Insights Failed</h2><p class="muted">${esc(err.message)}</p></div>`;
  }
}

// --- Folder Upload (button + recursive drag-and-drop) ---

async function handleUploadFolderTree(fileList) {
  const files = Array.from(fileList || []);
  if (!files.length) return;
  const entries = files.map((f) => {
    const rel = f.webkitRelativePath || f.name;
    const idx = rel.lastIndexOf("/");
    return { file: f, dir: idx > 0 ? rel.slice(0, idx) : "" };
  });
  await uploadStructuredEntries(entries);
}

async function collectDroppedEntries(dataTransfer) {
  const items = Array.from(dataTransfer.items || []);
  const entries = [];
  const walk = (entry, dir) =>
    new Promise((resolve) => {
      if (entry.isFile) {
        entry.file(
          (file) => {
            entries.push({ file, dir });
            resolve();
          },
          () => resolve(),
        );
      } else if (entry.isDirectory) {
        const reader = entry.createReader();
        const nextDir = dir ? `${dir}/${entry.name}` : entry.name;
        const readAll = () => {
          reader.readEntries(
            async (batch) => {
              if (!batch.length) {
                resolve();
                return;
              }
              for (const ch of batch) await walk(ch, nextDir);
              readAll();
            },
            () => resolve(),
          );
        };
        readAll();
      } else {
        resolve();
      }
    });

  let usedEntryAPI = false;
  for (const item of items) {
    const entry = item.webkitGetAsEntry ? item.webkitGetAsEntry() : null;
    if (entry) {
      usedEntryAPI = true;
      await walk(entry, "");
    }
  }
  if (!usedEntryAPI && dataTransfer.files?.length) {
    for (const f of dataTransfer.files) entries.push({ file: f, dir: "" });
  }
  return entries;
}

async function uploadStructuredEntries(entries) {
  if (!entries.length) return;
  const baseParent = state.breadcrumbs[state.breadcrumbs.length - 1];
  const folderCache = new Map([["", baseParent.id]]);
  state.uploading = { percent: 0, count: entries.length };
  renderDriveUI();

  let done = 0;
  try {
    for (const { file, dir } of entries) {
      let targetFolderId = folderCache.get(dir);
      if (!targetFolderId) {
        const res = await api.ensureFolderPath(baseParent.id, dir);
        targetFolderId = res.folderId;
        folderCache.set(dir, targetFolderId);
      }
      await api.uploadFiles(targetFolderId, [file], (filePct) => {
        const overall = Math.min(
          100,
          Math.round(((done + filePct / 100) / entries.length) * 100),
        );
        state.uploading = { percent: overall, count: entries.length };
        const fill = mainEl.querySelector(".upload-banner .progress-fill");
        const label = mainEl.querySelector(".upload-banner b");
        if (fill) fill.style.width = `${overall}%`;
        if (label) label.textContent = `${overall}%`;
      });
      done++;
    }
    toast(`Encrypted & uploaded ${done} file(s)`);
  } catch (err) {
    toast(err.message, true);
  } finally {
    state.uploading = null;
    await loadAndRenderDrive();
  }
}

async function handleUploadFiles(fileList) {
  if (!fileList || fileList.length === 0) return;
  const parent = state.breadcrumbs[state.breadcrumbs.length - 1];
  state.uploading = { percent: 0, count: fileList.length };
  renderDriveUI();
  try {
    await api.uploadFiles(parent.id, fileList, (pct) => {
      state.uploading = { percent: pct, count: fileList.length };
      const fill = mainEl.querySelector(".upload-banner .progress-fill");
      const label = mainEl.querySelector(".upload-banner b");
      if (fill) fill.style.width = `${pct}%`;
      if (label) label.textContent = `${pct}%`;
    });
    toast(`Encrypted & uploaded ${fileList.length} file(s)`);
  } catch (err) {
    toast(err.message, true);
  } finally {
    state.uploading = null;
    await loadAndRenderDrive();
  }
}

// --- Dual-Pane MEGA <-> Encrypted Google Drive Transfer Hub ---

async function loadDestPane() {
  const cur = state.destCrumbs[state.destCrumbs.length - 1];
  try {
    const res = await api.listFiles(cur.id, "");
    if (cur.id === "root") cur.id = res.parentId;
    if (state.destCrumbs.length === 1 && state.status?.driveRootFolderName) {
      state.destCrumbs[0].name = state.status.driveRootFolderName;
    }
    state.destFiles = res.items || [];
  } catch {
    state.destFiles = [];
  }
}

async function copyMegaIdsToDrive(ids, destFolderId, label) {
  if (!ids || ids.length === 0) return;
  try {
    await api.startMigration("", destFolderId, ids);
    toast(
      `Copying ${label || `${ids.length} item(s)`} → Encrypted Google Drive`,
    );
  } catch (err) {
    toast(err.message, true);
  }
}

async function renderMigrateHub() {
  const mega = state.status.mega || { loggedIn: false };
  if (mega.loggedIn && !state.megaTree) {
    try {
      const cur = state.megaCrumbs[state.megaCrumbs.length - 1];
      state.megaTree = await api.megaTree(cur.id);
    } catch {}
  }
  if (state.destFiles.length === 0 && state.destCrumbs[0].id === "root") {
    await loadDestPane();
  }

  const prog = state.migration || { state: "idle", logs: [] };
  const pct =
    prog.totalBytes > 0
      ? Math.min(
          100,
          Math.round((prog.transferredBytes / prog.totalBytes) * 100),
        )
      : 0;
  const isRunning = prog.state === "running";
  const destCur = state.destCrumbs[state.destCrumbs.length - 1];

  const leftCard = !mega.loggedIn
    ? `<div class="card">
        <h2>1. Connect MEGA</h2>
        <p class="muted">Sign in to MEGA so you can drag &amp; drop or copy/paste files straight into your encrypted Google Drive.</p>
        <form id="mega-login-form">
          <div class="field">
            <label>MEGA Email</label>
            <input class="input" name="email" type="email" required />
          </div>
          <div class="field">
            <label>MEGA Password</label>
            <input class="input" name="password" type="password" required />
          </div>
          <div class="field">
            <label>2FA Code (only if enabled on MEGA)</label>
            <input class="input" name="mfaCode" placeholder="6-digit authenticator code" />
          </div>
          <button type="submit" class="btn btn-primary full-width">Sign in to MEGA</button>
        </form>
      </div>`
    : `<div class="card">
        <div style="display:flex;justify-content:space-between;align-items:center;gap:8px;margin-bottom:6px;">
          <h2 style="margin:0;">🔴 MEGA</h2>
          <div style="display:flex;gap:6px;">
            <button id="btn-mega-selall" class="btn btn-ghost btn-sm">Select All</button>
            <button id="btn-mega-logout" class="btn btn-ghost btn-sm">Disconnect</button>
          </div>
        </div>
        <p class="muted" style="margin-bottom:8px;font-size:12px;">
          <b>${esc(mega.email)}</b> · Drag any item(s) to Google Drive on the right, or click Copy &amp; Paste.
        </p>
        <div class="breadcrumbs" style="margin-bottom:4px;">
          ${state.megaCrumbs
            .map(
              (c, idx) => `
            ${idx > 0 ? '<span class="crumb-sep">/</span>' : ""}
            <button class="crumb ${idx === state.megaCrumbs.length - 1 ? "current" : ""}" data-mcrumb="${idx}">${esc(c.name)}</button>
          `,
            )
            .join("")}
        </div>
        <div class="mega-list" id="mega-source-list">
          ${
            (state.megaTree?.items || [])
              .map((n) => {
                const checked = state.megaSelected.has(n.id);
                return `
            <div class="mega-row ${checked ? "selected" : ""}" draggable="true" data-mid="${esc(n.id)}" data-mtype="${n.type}" data-mname="${esc(n.name)}">
              <div class="mega-row-left">
                <input type="checkbox" class="mega-chk" data-chk="${esc(n.id)}" ${checked ? "checked" : ""} />
                <span>${n.type === 1 ? "📁" : "📄"}</span>
                <span class="mega-row-name" title="${esc(n.name)}">${esc(n.name)}</span>
              </div>
              <span style="color:var(--text-muted);font-size:12px;flex-shrink:0;">${n.type === 1 ? "Folder" : formatBytes(n.size)}</span>
            </div>`;
              })
              .join("") ||
            '<div style="padding:24px;text-align:center;color:var(--text-muted);">Empty folder</div>'
          }
        </div>
        <div class="pane-bar">
          <button id="btn-mega-copy" class="btn btn-secondary btn-sm" ${state.megaSelected.size === 0 ? "disabled" : ""}>
            📋 Copy Selected (${state.megaSelected.size})
          </button>
          <button id="btn-start-migrate" class="btn btn-primary btn-sm" ${isRunning ? "disabled" : ""}>
            ⚡ Copy Entire Folder →
          </button>
        </div>
      </div>`;

  const rightCard = `
    <div class="card">
      <div style="display:flex;justify-content:space-between;align-items:center;gap:8px;margin-bottom:6px;">
        <h2 style="margin:0;">🔒 Google Drive Vault</h2>
        <div style="display:flex;gap:6px;">
          <button id="btn-dest-mkdir" class="btn btn-ghost btn-sm">📁 New Folder</button>
          <button id="btn-dest-refresh" class="btn btn-ghost btn-sm">↻</button>
        </div>
      </div>
      <p class="muted" style="margin-bottom:8px;font-size:12px;">
        Drop MEGA files/folders anywhere below (or onto a specific folder) to encrypt &amp; copy them here.
      </p>
      <div class="breadcrumbs" style="margin-bottom:4px;">
        ${state.destCrumbs
          .map(
            (c, idx) => `
          ${idx > 0 ? '<span class="crumb-sep">/</span>' : ""}
          <button class="crumb ${idx === state.destCrumbs.length - 1 ? "current" : ""}" data-dcrumb="${idx}">${esc(c.name)}</button>
        `,
          )
          .join("")}
      </div>
      <div class="mega-list" id="drive-drop-list" data-dest-id="${esc(destCur.id)}">
        ${
          state.destFiles
            .map(
              (item) => `
          <div class="mega-row ${item.isFolder ? "drive-folder-drop" : ""}" data-did="${esc(item.id)}" data-dfolder="${item.isFolder ? "1" : "0"}" data-dname="${esc(item.name)}">
            <div class="mega-row-left">
              <span>${iconFor(item)}</span>
              <span class="mega-row-name" title="${esc(item.name)}">${esc(item.name)}</span>
            </div>
            <span style="color:var(--text-muted);font-size:12px;flex-shrink:0;">${item.isFolder ? "Drop or open" : formatBytes(item.size)}</span>
          </div>
        `,
            )
            .join("") ||
          '<div style="padding:36px;text-align:center;color:var(--text-muted);">Drop MEGA files or folders here</div>'
        }
      </div>
      <div class="pane-bar">
        ${
          state.clipboard
            ? `<span class="clipboard-pill">📋 Ready: ${esc(state.clipboard.label)}</span>
             <button id="btn-drive-paste" class="btn btn-primary btn-sm" ${isRunning ? "disabled" : ""}>📥 Paste Here</button>`
            : `<span style="font-size:12px;color:var(--text-muted);">Tip: Drag from MEGA or use Copy (⌘C) &amp; Paste (⌘V)</span>`
        }
      </div>
    </div>
  `;

  const monitorCard = `
    <div class="card" style="margin-top:20px;">
      <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:8px;">
        <h2 style="margin:0;font-size:16px;">Transfer Activity</h2>
        <div style="display:flex;align-items:center;gap:8px;">
          ${isRunning ? `<button id="btn-cancel-migrate" class="btn btn-danger btn-sm">Stop</button>` : ""}
          <span class="enc-tag" style="text-transform:uppercase;">${esc(prog.state || "idle")}</span>
        </div>
      </div>
      <div style="display:flex;justify-content:space-between;font-size:12px;color:var(--text-muted);margin-bottom:6px;">
        <span>${esc(prog.currentFile || (isRunning ? "Preparing..." : "Idle — drag or paste items to start"))}</span>
        <b>${pct}% · ${formatBytes(prog.bytesPerSec || 0)}/s</b>
      </div>
      <div class="progress-track" style="height:8px;margin-bottom:12px;">
        <div class="progress-fill" style="width:${pct}%"></div>
      </div>
      <div class="stat-row" style="margin:0 0 12px;">
        <div class="stat-tile"><div class="stat-val">${prog.completedFiles || 0} / ${prog.totalFiles || 0}</div><div class="stat-lbl">Copied</div></div>
        <div class="stat-tile"><div class="stat-val">${prog.skippedFiles || 0}</div><div class="stat-lbl">Skipped</div></div>
        <div class="stat-tile"><div class="stat-val">${prog.failedFiles || 0}</div><div class="stat-lbl">Failed</div></div>
        <div class="stat-tile"><div class="stat-val">${formatBytes(prog.transferredBytes || 0)}</div><div class="stat-lbl">Transferred</div></div>
      </div>
      <div class="log-box" style="height:140px;">
        ${
          (prog.logs || [])
            .slice()
            .reverse()
            .map(
              (l) => `
          <div class="log-line ${esc(l.level)}">[${esc(l.time)}] ${esc(l.message)}</div>
        `,
            )
            .join("") ||
          '<div class="log-line skip">Existing files with matching encrypted size are skipped automatically.</div>'
        }
      </div>
    </div>
  `;

  mainEl.innerHTML = `<div class="migrate-grid">${leftCard}${rightCard}</div>${monitorCard}`;

  // Wire MEGA login
  const loginForm = $("#mega-login-form");
  if (loginForm) {
    loginForm.onsubmit = async (e) => {
      e.preventDefault();
      const fd = new FormData(e.target);
      const btn = e.target.querySelector('button[type="submit"]');
      btn.disabled = true;
      btn.textContent = "Signing in & decrypting MEGA tree...";
      try {
        await api.megaLogin(
          fd.get("email"),
          fd.get("password"),
          fd.get("mfaCode"),
        );
        state.megaCrumbs = [{ id: "", name: "MEGA Cloud Drive" }];
        state.megaTree = null;
        state.megaSelected.clear();
        toast("Connected to MEGA");
        await refreshStatus();
      } catch (err) {
        toast(err.message, true);
        btn.disabled = false;
        btn.textContent = "Sign in to MEGA";
      }
    };
  }

  const logoutBtn = $("#btn-mega-logout");
  if (logoutBtn) {
    logoutBtn.onclick = async () => {
      await api.megaLogout();
      state.megaTree = null;
      state.megaSelected.clear();
      state.clipboard = null;
      await refreshStatus();
    };
  }

  const selAllBtn = $("#btn-mega-selall");
  if (selAllBtn) {
    selAllBtn.onclick = () => {
      const items = state.megaTree?.items || [];
      if (state.megaSelected.size === items.length) {
        state.megaSelected.clear();
      } else {
        items.forEach((n) => state.megaSelected.add(n.id));
      }
      renderMigrateHub();
    };
  }

  mainEl.querySelectorAll("[data-mcrumb]").forEach((btn) => {
    btn.onclick = async () => {
      const idx = Number(btn.dataset.mcrumb);
      state.megaCrumbs = state.megaCrumbs.slice(0, idx + 1);
      state.megaSelected.clear();
      state.megaTree = await api.megaTree(
        state.megaCrumbs[state.megaCrumbs.length - 1].id,
      );
      renderMigrateHub();
    };
  });

  // Wire MEGA rows: checkbox select, double-click/click folder to open, and HTML5 dragstart!
  mainEl.querySelectorAll("#mega-source-list .mega-row").forEach((row) => {
    const id = row.dataset.mid;
    const isFolder = Number(row.dataset.mtype) === 1;
    const name = row.dataset.mname;
    const chk = row.querySelector(".mega-chk");

    chk.onclick = (e) => {
      e.stopPropagation();
      if (chk.checked) state.megaSelected.add(id);
      else state.megaSelected.delete(id);
      renderMigrateHub();
    };

    row.onclick = async () => {
      if (isFolder) {
        state.megaCrumbs.push({ id, name });
        state.megaSelected.clear();
        state.megaTree = await api.megaTree(id);
        renderMigrateHub();
      } else {
        if (state.megaSelected.has(id)) state.megaSelected.delete(id);
        else state.megaSelected.add(id);
        renderMigrateHub();
      }
    };

    row.ondragstart = (e) => {
      const ids =
        state.megaSelected.has(id) && state.megaSelected.size > 0
          ? Array.from(state.megaSelected)
          : [id];
      const label = ids.length === 1 ? name : `${ids.length} MEGA items`;
      e.dataTransfer.setData(
        "application/x-vaultdrive-mega",
        JSON.stringify({ ids, label }),
      );
      e.dataTransfer.effectAllowed = "copy";
    };
  });

  const copyBtn = $("#btn-mega-copy");
  if (copyBtn) {
    copyBtn.onclick = () => {
      if (state.megaSelected.size === 0) return;
      const ids = Array.from(state.megaSelected);
      state.clipboard = { ids, label: `${ids.length} item(s) from MEGA` };
      toast(
        `Copied ${ids.length} item(s) — click "Paste Here" on Google Drive`,
      );
      renderMigrateHub();
    };
  }

  const startBtn = $("#btn-start-migrate");
  if (startBtn) {
    startBtn.onclick = async () => {
      try {
        const cur = state.megaCrumbs[state.megaCrumbs.length - 1];
        await api.startMigration(cur.id, destCur.id);
        toast(`Copying entire folder → ${destCur.name}`);
      } catch (err) {
        toast(err.message, true);
      }
    };
  }

  // Wire Google Drive destination pane (breadcrumbs, open folder, new folder, drop zone, paste)
  mainEl.querySelectorAll("[data-dcrumb]").forEach((btn) => {
    btn.onclick = async () => {
      const idx = Number(btn.dataset.dcrumb);
      state.destCrumbs = state.destCrumbs.slice(0, idx + 1);
      await loadDestPane();
      renderMigrateHub();
    };
  });

  $("#btn-dest-refresh").onclick = async () => {
    await loadDestPane();
    renderMigrateHub();
  };

  $("#btn-dest-mkdir").onclick = async () => {
    const name = await openPrompt(
      "New Encrypted Folder in Google Drive",
      "",
      "Create",
    );
    if (!name) return;
    try {
      await api.createFolder(destCur.id, name);
      await loadDestPane();
      renderMigrateHub();
    } catch (err) {
      toast(err.message, true);
    }
  };

  const pasteBtn = $("#btn-drive-paste");
  if (pasteBtn) {
    pasteBtn.onclick = () => {
      if (!state.clipboard) return;
      copyMegaIdsToDrive(
        state.clipboard.ids,
        destCur.id,
        state.clipboard.label,
      );
    };
  }

  const dropList = $("#drive-drop-list");
  dropList.ondragover = (e) => {
    if (e.dataTransfer.types.includes("application/x-vaultdrive-mega")) {
      e.preventDefault();
      e.dataTransfer.dropEffect = "copy";
      dropList.classList.add("drop-active");
    }
  };
  dropList.ondragleave = (e) => {
    if (!dropList.contains(e.relatedTarget))
      dropList.classList.remove("drop-active");
  };
  dropList.ondrop = (e) => {
    const raw = e.dataTransfer.getData("application/x-vaultdrive-mega");
    if (!raw) return;
    e.preventDefault();
    dropList.classList.remove("drop-active");
    const payload = JSON.parse(raw);
    copyMegaIdsToDrive(payload.ids, destCur.id, payload.label);
  };

  mainEl.querySelectorAll("#drive-drop-list .mega-row").forEach((row) => {
    const isFolder = row.dataset.dfolder === "1";
    const did = row.dataset.did;
    const dname = row.dataset.dname;
    if (isFolder) {
      row.onclick = async () => {
        state.destCrumbs.push({ id: did, name: dname });
        await loadDestPane();
        renderMigrateHub();
      };
      row.ondragover = (e) => {
        if (e.dataTransfer.types.includes("application/x-vaultdrive-mega")) {
          e.preventDefault();
          e.stopPropagation();
          row.classList.add("drop-folder-hover");
        }
      };
      row.ondragleave = () => row.classList.remove("drop-folder-hover");
      row.ondrop = (e) => {
        const raw = e.dataTransfer.getData("application/x-vaultdrive-mega");
        if (!raw) return;
        e.preventDefault();
        e.stopPropagation();
        row.classList.remove("drop-folder-hover");
        dropList.classList.remove("drop-active");
        const payload = JSON.parse(raw);
        copyMegaIdsToDrive(payload.ids, did, `${payload.label} into ${dname}`);
      };
    }
  });

  const cancelBtn = $("#btn-cancel-migrate");
  if (cancelBtn) {
    cancelBtn.onclick = async () => {
      await api.cancelMigration();
      toast("Stopping transfer...");
    };
  }
}

function openShareModal(item) {
  const modal = $("#share-modal");
  $("#share-filename").textContent = `${item.name} (${formatBytes(item.size)})`;
  $("#share-result").classList.add("hidden");
  $("#share-ttl").value = "24";
  $("#share-max").value = "0";
  modal.classList.remove("hidden");

  const close = () => modal.classList.add("hidden");
  $("#share-close").onclick = close;
  modal.onclick = (e) => {
    if (e.target.id === "share-modal") close();
  };

  $("#share-form").onsubmit = async (e) => {
    e.preventDefault();
    try {
      const res = await api.createShare(
        item.id,
        Number($("#share-ttl").value) || 24,
        Number($("#share-max").value) || 0,
      );
      $("#share-url-box").textContent = res.url;
      $("#share-result").classList.remove("hidden");
      if (navigator.clipboard) {
        await navigator.clipboard.writeText(res.url).catch(() => {});
        toast("Share link created & copied to clipboard!");
      }
      $("#share-copy").onclick = async () => {
        if (navigator.clipboard) {
          await navigator.clipboard.writeText(res.url).catch(() => {});
          toast("Copied share link");
        }
      };
    } catch (err) {
      toast(err.message, true);
    }
  };
}

// --- Settings, Session Manager, Auto-Lock & rclone.conf Export ---

async function renderSettings() {
  const st = state.status;
  let sessionData = { autoLockMinutes: st.autoLockMinutes || 30, sessions: [] };
  let shareData = { baseUrl: "", shares: [] };
  if (st.vaultUnlocked) {
    try {
      [sessionData, shareData] = await Promise.all([
        api.listSessions(),
        api.listShares(),
      ]);
    } catch {}
  }

  const shortUA = (ua) => {
    if (!ua) return "Unknown device";
    if (/iPhone/i.test(ua)) return "📱 iPhone Safari";
    if (/iPad/i.test(ua)) return "📱 iPad";
    if (/Android/i.test(ua)) return "📱 Android";
    if (/Macintosh/i.test(ua) && /Chrome/i.test(ua)) return "💻 Mac · Chrome";
    if (/Macintosh/i.test(ua) && /Safari/i.test(ua)) return "💻 Mac · Safari";
    if (/Windows/i.test(ua)) return "💻 Windows";
    return ua.slice(0, 48);
  };

  const sessionsHTML = !st.vaultUnlocked
    ? `<p class="muted">Unlock your vault to view or manage active sessions.</p>`
    : (sessionData.sessions || [])
        .map(
          (s) => `
        <div class="session-row">
          <div>
            <b>${esc(shortUA(s.userAgent))}</b> ${s.isCurrent ? '<span class="enc-tag">This device</span>' : ""}
            <div style="color:var(--text-muted);margin-top:2px;">IP: ${esc(s.ip)} · Last active: ${new Date(s.lastActive).toLocaleTimeString()}</div>
          </div>
          <button class="btn btn-danger btn-sm" data-revoke-sess="${esc(s.id)}">Revoke</button>
        </div>`,
        )
        .join("") || `<p class="muted">No active sessions.</p>`;

  const sharesHTML = !st.vaultUnlocked
    ? `<p class="muted">Unlock your vault to manage share links.</p>`
    : (shareData.shares || [])
        .map((sh) => {
          const u = `${shareData.baseUrl}/s/${sh.token}`;
          return `
        <div class="session-row">
          <div style="min-width:0;overflow:hidden;">
            <b style="display:block;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;">${esc(sh.name)}</b>
            <div style="color:var(--text-muted);margin-top:2px;">Downloads: ${sh.downloads}${sh.maxDownloads ? ` / ${sh.maxDownloads}` : ""} · Expires ${new Date(sh.expiresAt).toLocaleString()}</div>
          </div>
          <div style="display:flex;gap:6px;flex-shrink:0;">
            <button class="btn btn-secondary btn-sm" data-copy-share="${esc(u)}">Copy</button>
            <button class="btn btn-danger btn-sm" data-revoke-share="${esc(sh.token)}">Revoke</button>
          </div>
        </div>`;
        })
        .join("") ||
      `<p class="muted">No active share links. Click 🔗 on any file to create one.</p>`;

  const curMins = sessionData.autoLockMinutes || 30;
  mainEl.innerHTML = `
    <div class="migrate-grid">
      <div class="card">
        <h2>Vault &amp; Google Drive</h2>
        <p class="muted">
          Root Drive Folder: <b>${esc(st.driveRootFolderName)}</b><br/>
          Filename Encryption: <b>${esc(st.nameEncryptionMode)}</b><br/>
          Google Drive: <b>${st.googleConnected ? st.driveAbout?.email || "Connected" : "Not connected"}</b>
        </p>
        ${
          st.vaultUnlocked
            ? `
          <div class="field" style="max-width:260px;">
            <label>Auto-Lock Inactivity Timeout</label>
            <select id="autolock-select" class="input">
              <option value="15" ${curMins === 15 ? "selected" : ""}>15 minutes</option>
              <option value="30" ${curMins === 30 ? "selected" : ""}>30 minutes</option>
              <option value="120" ${curMins === 120 ? "selected" : ""}>2 hours</option>
              <option value="480" ${curMins === 480 ? "selected" : ""}>8 hours</option>
              <option value="1440" ${curMins === 1440 ? "selected" : ""}>24 hours</option>
            </select>
          </div>`
            : ""
        }
        <div style="display:flex;gap:10px;flex-wrap:wrap;margin-top:12px;">
          ${st.vaultUnlocked ? `<button id="btn-set-lock" class="btn btn-secondary">🔒 Lock Vault</button>` : ""}
          ${st.googleConnected ? `<button id="btn-set-disc" class="btn btn-danger">Disconnect Google Drive</button>` : ""}
        </div>

        <div style="margin-top:24px;padding-top:18px;border-top:1px solid var(--border);">
          <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:10px;">
            <h3 style="margin:0;font-size:15px;">Active Unlocked Sessions</h3>
            ${st.vaultUnlocked ? `<button id="btn-revoke-all" class="btn btn-danger btn-sm">Revoke All</button>` : ""}
          </div>
          ${sessionsHTML}
        </div>
        <div style="margin-top:24px;padding-top:18px;border-top:1px solid var(--border);">
          <h3 style="margin:0 0 10px;font-size:15px;">Active Share Links</h3>
          ${sharesHTML}
        </div>
      </div>

      <div class="card">
        <h2>Zero Lock-In · Export rclone.conf</h2>
        <p class="muted">
          VaultDrive uses the exact <b>rclone crypt</b> format (64 KiB NaCl SecretBox chunks + EME-AES filenames).
          Enter your passphrase below to generate a ready-to-use <code>rclone.conf</code> snippet so you can always mount or sync your Google Drive with <code>rclone</code> directly.
        </p>
        <form id="rclone-form">
          <div class="field">
            <label>Vault Passphrase</label>
            <input class="input" name="password" type="password" required />
          </div>
          <div class="field">
            <label>Optional Salt (if used)</label>
            <input class="input" name="salt" type="password" />
          </div>
          <button type="submit" class="btn btn-primary btn-sm">Generate rclone.conf</button>
        </form>
        <pre id="rclone-out" class="code-box hidden" style="margin-top:14px;"></pre>
      </div>
    </div>
  `;

  const lockBtn = $("#btn-set-lock");
  if (lockBtn)
    lockBtn.onclick = async () => {
      await api.lockVault();
      toast("Vault locked");
      refreshStatus();
    };
  const discBtn = $("#btn-set-disc");
  if (discBtn)
    discBtn.onclick = async () => {
      if (
        !confirm(
          "Disconnect Google Drive? Your encrypted files remain safe on Google Drive.",
        )
      )
        return;
      await api.disconnectGoogle();
      toast("Disconnected Google Drive");
      refreshStatus();
    };

  const alSel = $("#autolock-select");
  if (alSel) {
    alSel.onchange = async () => {
      try {
        await api.setAutoLock(Number(alSel.value));
        toast(
          `Auto-lock updated to ${alSel.options[alSel.selectedIndex].text}`,
        );
      } catch (err) {
        toast(err.message, true);
      }
    };
  }

  const revAll = $("#btn-revoke-all");
  if (revAll) {
    revAll.onclick = async () => {
      await api.revokeSession("all");
      toast("All sessions revoked & vault locked");
      refreshStatus();
    };
  }
  mainEl.querySelectorAll("[data-revoke-sess]").forEach((btn) => {
    btn.onclick = async () => {
      await api.revokeSession(btn.dataset.revokeSess);
      toast("Session revoked");
      renderSettings();
    };
  });
  mainEl.querySelectorAll("[data-copy-share]").forEach((btn) => {
    btn.onclick = async () => {
      if (navigator.clipboard) {
        await navigator.clipboard
          .writeText(btn.dataset.copyShare)
          .catch(() => {});
        toast("Share link copied");
      }
    };
  });
  mainEl.querySelectorAll("[data-revoke-share]").forEach((btn) => {
    btn.onclick = async () => {
      await api.revokeShare(btn.dataset.revokeShare);
      toast("Share link revoked");
      renderSettings();
    };
  });

  $("#rclone-form").onsubmit = async (e) => {
    e.preventDefault();
    const fd = new FormData(e.target);
    try {
      const res = await api.exportRcloneConfig(
        fd.get("password"),
        fd.get("salt") || "",
      );
      const out = $("#rclone-out");
      out.textContent = res.config;
      out.classList.remove("hidden");
      if (navigator.clipboard) {
        await navigator.clipboard.writeText(res.config).catch(() => {});
        toast("rclone.conf generated & copied to clipboard");
      }
    } catch (err) {
      toast(err.message, true);
    }
  };
}

// --- Global Wiring ---

function switchView(view) {
  if (state.view !== view) {
    state.view = view;
    pushNavState();
  }
  closeMobileSidebar();
  updateChrome();
  renderView();
}

function closeMobileSidebar() {
  $("#sidebar").classList.remove("open");
  $("#sidebar-backdrop").classList.add("hidden");
}

function initGlobalHandlers() {
  document.querySelectorAll(".nav-item").forEach((btn) => {
    btn.onclick = () => switchView(btn.dataset.view);
  });

  $("#btn-menu").onclick = () => {
    $("#sidebar").classList.toggle("open");
    $("#sidebar-backdrop").classList.toggle("hidden");
  };
  $("#sidebar-backdrop").onclick = closeMobileSidebar;

  $("#btn-lock-sidebar").onclick = async () => {
    await api.lockVault();
    toast("Vault locked");
    await refreshStatus();
  };

  $("#preview-close").onclick = () => closePreview(false);
  $("#preview-share").onclick = () => {
    const item = state.preview.list[state.preview.index];
    if (item) openShareModal(item);
  };
  $("#preview-prev").onclick = () => renderPreviewAt(state.preview.index - 1);
  $("#preview-next").onclick = () => renderPreviewAt(state.preview.index + 1);
  $("#preview-edit").onclick = () => {
    const body = $("#preview-body");
    body.innerHTML = `<textarea id="cinema-editor" class="preview-editor"></textarea>`;
    $("#cinema-editor").value = state.preview.rawText || "";
    $("#cinema-editor").focus();
    $("#preview-edit").classList.add("hidden");
    $("#preview-save").classList.remove("hidden");
  };
  $("#preview-save").onclick = async () => {
    const ed = $("#cinema-editor");
    const item = state.preview.list[state.preview.index];
    if (!ed || !item) return;
    const btn = $("#preview-save");
    btn.disabled = true;
    btn.textContent = "Encrypting & saving...";
    try {
      await api.updateFileContent(item.id, ed.value);
      state.preview.rawText = ed.value;
      toast(`Saved "${item.name}" encrypted to Google Drive`);
      $("#preview-body").innerHTML =
        `<pre id="cinema-text" class="preview-text"></pre>`;
      $("#cinema-text").textContent = ed.value;
      btn.classList.add("hidden");
      $("#preview-edit").classList.remove("hidden");
    } catch (err) {
      toast(err.message, true);
    } finally {
      btn.disabled = false;
      btn.textContent = "💾 Save Encrypted";
    }
  };

  // Mobile Cinema Touch Gestures: swipe left/right (Prev/Next) + double-tap left/right (±10s on video)
  let touchStartX = 0;
  let touchStartY = 0;
  let lastTapTime = 0;
  const showSeekToast = (side, label) => {
    const el = document.createElement("div");
    el.className = `seek-toast ${side}`;
    el.textContent = label;
    $("#preview-modal").appendChild(el);
    setTimeout(() => el.remove(), 650);
  };
  $("#preview-body").addEventListener(
    "touchstart",
    (e) => {
      if (e.touches.length !== 1) return;
      touchStartX = e.touches[0].clientX;
      touchStartY = e.touches[0].clientY;
    },
    { passive: true },
  );
  $("#preview-body").addEventListener(
    "touchend",
    (e) => {
      if (!state.preview.open || e.changedTouches.length !== 1) return;
      const dx = e.changedTouches[0].clientX - touchStartX;
      const dy = e.changedTouches[0].clientY - touchStartY;
      if (
        Math.abs(dx) > 65 &&
        Math.abs(dy) < 55 &&
        state.preview.list.length > 1
      ) {
        if (dx < 0) renderPreviewAt(state.preview.index + 1);
        else renderPreviewAt(state.preview.index - 1);
        return;
      }
      // Double-tap seek ±10s on video
      const video = $("#cinema-video");
      if (video && Math.abs(dx) < 15 && Math.abs(dy) < 15) {
        const now = Date.now();
        if (now - lastTapTime < 300) {
          const half = window.innerWidth / 2;
          if (e.changedTouches[0].clientX < half) {
            video.currentTime = Math.max(0, video.currentTime - 10);
            showSeekToast("left", "⏪ -10s");
          } else {
            video.currentTime = Math.min(
              video.duration || Infinity,
              video.currentTime + 10,
            );
            showSeekToast("right", "+10s ⏩");
          }
          lastTapTime = 0;
        } else {
          lastTapTime = now;
        }
      }
    },
    { passive: true },
  );
  $("#preview-speed").onchange = (e) => {
    const media = $("#cinema-video") || $("#cinema-audio");
    if (media) media.playbackRate = parseFloat(e.target.value) || 1;
  };
  $("#preview-pip").onclick = async () => {
    const video = $("#cinema-video");
    if (!video) return;
    try {
      if (document.pictureInPictureElement)
        await document.exitPictureInPicture();
      else await video.requestPictureInPicture();
    } catch (err) {
      toast(err.message, true);
    }
  };
  $("#preview-fs").onclick = () => {
    const modal = $("#preview-modal");
    if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
    else modal.requestFullscreen().catch(() => {});
  };
  $("#preview-modal").addEventListener("mousemove", resetCinemaIdle);
  $("#preview-modal").addEventListener("touchstart", resetCinemaIdle, {
    passive: true,
  });

  document.addEventListener("keydown", (e) => {
    if (state.preview.open) {
      resetCinemaIdle();
      const media = $("#cinema-video") || $("#cinema-audio");
      const cur = state.preview.list[state.preview.index];
      if (e.key === "Escape") {
        closePreview();
        return;
      }
      if (e.shiftKey && e.key === "ArrowLeft") {
        e.preventDefault();
        renderPreviewAt(state.preview.index - 1);
        return;
      }
      if (e.shiftKey && e.key === "ArrowRight") {
        e.preventDefault();
        renderPreviewAt(state.preview.index + 1);
        return;
      }
      if (cur && cur.category === "image") {
        if (e.key === "ArrowLeft") {
          e.preventDefault();
          renderPreviewAt(state.preview.index - 1);
          return;
        }
        if (e.key === "ArrowRight") {
          e.preventDefault();
          renderPreviewAt(state.preview.index + 1);
          return;
        }
      }
      if (media) {
        if (e.key === " " || e.key.toLowerCase() === "k") {
          e.preventDefault();
          if (media.paused) media.play().catch(() => {});
          else media.pause();
        } else if (e.key === "ArrowLeft") {
          e.preventDefault();
          media.currentTime = Math.max(0, media.currentTime - 10);
        } else if (e.key === "ArrowRight") {
          e.preventDefault();
          media.currentTime = Math.min(
            media.duration || Infinity,
            media.currentTime + 10,
          );
        } else if (e.key === "ArrowUp") {
          e.preventDefault();
          media.volume = Math.min(1, media.volume + 0.1);
        } else if (e.key === "ArrowDown") {
          e.preventDefault();
          media.volume = Math.max(0, media.volume - 0.1);
        } else if (e.key.toLowerCase() === "m") {
          media.muted = !media.muted;
        } else if (e.key.toLowerCase() === "f") {
          $("#preview-fs").click();
        } else if (e.key.toLowerCase() === "p") {
          $("#preview-pip").click();
        }
      }
      return;
    }

    if (
      state.view !== "migrate" ||
      ["INPUT", "TEXTAREA"].includes(document.activeElement?.tagName)
    )
      return;
    if (
      (e.metaKey || e.ctrlKey) &&
      e.key.toLowerCase() === "c" &&
      state.megaSelected.size > 0
    ) {
      e.preventDefault();
      const ids = Array.from(state.megaSelected);
      state.clipboard = { ids, label: `${ids.length} item(s) from MEGA` };
      toast(
        `Copied ${ids.length} item(s) — press ⌘V / Ctrl+V to paste into Google Drive`,
      );
      renderMigrateHub();
    } else if (
      (e.metaKey || e.ctrlKey) &&
      e.key.toLowerCase() === "v" &&
      state.clipboard
    ) {
      e.preventDefault();
      const destCur = state.destCrumbs[state.destCrumbs.length - 1];
      copyMegaIdsToDrive(
        state.clipboard.ids,
        destCur.id,
        state.clipboard.label,
      );
    }
  });

  let searchTimer;
  $("#search-input").oninput = (e) => {
    state.search = e.target.value;
    clearTimeout(searchTimer);
    searchTimer = setTimeout(() => {
      if (["drive", "recent", "videos", "photos", "audio"].includes(state.view))
        loadAndRenderDrive();
    }, 250);
  };

  // Drag & drop OS files to upload anywhere when in Cloud Drive (ignore internal drag-to-move)
  let dragDepth = 0;
  window.addEventListener("dragenter", (e) => {
    if (state.view !== "drive" || !state.status?.vaultUnlocked) return;
    if (!e.dataTransfer?.types?.includes("Files")) return;
    e.preventDefault();
    dragDepth++;
    $("#drop-overlay").classList.remove("hidden");
  });
  window.addEventListener("dragover", (e) => {
    if (state.view !== "drive" || !state.status?.vaultUnlocked) return;
    if (!e.dataTransfer?.types?.includes("Files")) return;
    e.preventDefault();
  });
  window.addEventListener("dragleave", (e) => {
    if (!e.dataTransfer?.types?.includes("Files")) return;
    dragDepth = Math.max(0, dragDepth - 1);
    if (dragDepth === 0) $("#drop-overlay").classList.add("hidden");
  });
  window.addEventListener("drop", async (e) => {
    if (!e.dataTransfer?.types?.includes("Files")) return;
    e.preventDefault();
    dragDepth = 0;
    $("#drop-overlay").classList.add("hidden");
    if (state.view === "drive" && state.status?.vaultUnlocked) {
      const entries = await collectDroppedEntries(e.dataTransfer);
      if (entries.length) {
        if (entries.some((x) => x.dir)) {
          await uploadStructuredEntries(entries);
        } else {
          await handleUploadFiles(entries.map((x) => x.file));
        }
      }
    }
  });

  // Live SSE subscription for migration progress
  state.sseClose = api.subscribeMigration(async (prog) => {
    const prevRunning = state.migration?.state === "running";
    state.migration = prog;
    $("#nav-migrate-badge").classList.toggle(
      "hidden",
      prog.state !== "running",
    );
    if (prevRunning && prog.state === "completed") {
      toast(`Transfer finished (${prog.completedFiles} copied)`);
      await loadDestPane();
    }
    if (state.view === "migrate") {
      renderMigrateHub();
    }
  });

  // Seed a guard history entry + active entry so pressing Back at root never exits the app
  history.replaceState({ vd: "guard" }, "");
  history.pushState(
    {
      vd: true,
      view: state.view,
      breadcrumbs: state.breadcrumbs.map((b) => ({ ...b })),
    },
    "",
  );
  window.addEventListener("popstate", (e) => {
    if (state.preview.open) {
      closePreview(true);
      return;
    }
    const st = e.state;
    if (st && st.vd === true) {
      suppressHistoryPush = true;
      state.view = st.view || "drive";
      if (Array.isArray(st.breadcrumbs) && st.breadcrumbs.length > 0) {
        state.breadcrumbs = st.breadcrumbs;
      }
      updateChrome();
      renderView().finally(() => {
        suppressHistoryPush = false;
      });
    } else {
      // Hit guard entry at root: re-push active state so user stays inside VaultDrive
      const atRoot = state.view === "drive" && state.breadcrumbs.length <= 1;
      state.view = "drive";
      state.breadcrumbs = state.breadcrumbs.slice(0, 1);
      history.pushState(
        {
          vd: true,
          view: "drive",
          breadcrumbs: state.breadcrumbs.map((b) => ({ ...b })),
        },
        "",
      );
      if (!atRoot) {
        updateChrome();
        renderView();
      }
    }
  });

  // Check OAuth redirect feedback
  const params = new URLSearchParams(window.location.search);
  if (params.get("connected") === "1") {
    toast("Google Drive connected!");
    history.replaceState({}, "", "/");
  } else if (params.get("authError")) {
    toast(`Google Sign-in error: ${params.get("authError")}`, true);
    history.replaceState({}, "", "/");
  }
}

initGlobalHandlers();
refreshStatus();

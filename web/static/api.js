// VaultDrive API client — clean, dependency-free, reusable in web PWA or React Native.

async function request(path, options = {}) {
  const res = await fetch(path, {
    credentials: "same-origin",
    ...options,
    headers: {
      ...(options.body && !(options.body instanceof FormData)
        ? { "Content-Type": "application/json" }
        : {}),
      ...(options.headers || {}),
    },
  });
  const text = await res.text();
  let data = {};
  try {
    data = text ? JSON.parse(text) : {};
  } catch {
    data = { error: text };
  }
  if (!res.ok) {
    throw new Error(data.error || `HTTP ${res.status}`);
  }
  return data;
}

let plainMode = false;

function withLoc(path, loc) {
  const params = [];
  if (loc && loc !== "primary") params.push(`loc=${encodeURIComponent(loc)}`);
  if (plainMode) params.push("plain=1");
  if (params.length === 0) return path;
  const sep = path.includes("?") ? "&" : "?";
  return `${path}${sep}${params.join("&")}`;
}

export const api = {
  setPlainMode: (on) => {
    plainMode = Boolean(on);
  },
  getStatus: () => request("/api/status"),

  listLocations: () => request("/api/locations"),
  addLocation: (payload) =>
    request("/api/locations", {
      method: "POST",
      body: JSON.stringify(payload),
    }),
  removeLocation: (id) =>
    request(`/api/locations/${encodeURIComponent(id)}`, { method: "DELETE" }),
  meshTransfer: (
    srcLoc,
    dstLoc,
    ids,
    move = false,
    dstFolderId = "root",
    srcPlain = undefined,
    dstPlain = undefined,
  ) =>
    request("/api/mesh/transfer", {
      method: "POST",
      body: JSON.stringify({
        srcLoc,
        dstLoc,
        dstFolderId,
        ids,
        move,
        ...(srcPlain !== undefined ? { srcPlain } : {}),
        ...(dstPlain !== undefined ? { dstPlain } : {}),
      }),
    }),

  listReplications: () => request("/api/replications"),
  addReplication: (srcLoc, folderId, folderName, plain = false) =>
    request("/api/replications", {
      method: "POST",
      body: JSON.stringify({ srcLoc, folderId, folderName, plain }),
    }),
  removeReplication: (id) =>
    request(`/api/replications/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
  runReplications: () => request("/api/replications/run", { method: "POST" }),

  saveGoogleConfig: (clientId, clientSecret, driveRootFolderName) =>
    request("/api/auth/google/config", {
      method: "POST",
      body: JSON.stringify({ clientId, clientSecret, driveRootFolderName }),
    }),

  disconnectGoogle: () =>
    request("/api/auth/google/disconnect", { method: "POST" }),

  unlockVault: (password, salt, nameMode, reset = false) =>
    request("/api/vault/unlock", {
      method: "POST",
      body: JSON.stringify({ password, salt, nameMode, reset }),
    }),

  lockVault: () => request("/api/vault/lock", { method: "POST" }),

  exportRcloneConfig: (password, salt) =>
    request("/api/vault/rclone-config", {
      method: "POST",
      body: JSON.stringify({ password, salt }),
    }),

  listFiles: (
    parentId = "",
    q = "",
    view = "",
    globalSearch = false,
    refresh = false,
    loc = "",
    plainOverride = undefined,
  ) => {
    const params = new URLSearchParams();
    if (parentId) params.set("parentId", parentId);
    if (q) params.set("q", q);
    if (view) params.set("view", view);
    if (globalSearch) params.set("global", "1");
    if (refresh) params.set("refresh", "1");
    if (loc && loc !== "primary") params.set("loc", loc);
    const usePlain = plainOverride !== undefined ? plainOverride : plainMode;
    if (usePlain) params.set("plain", "1");
    return request(`/api/files?${params.toString()}`);
  },

  ensureFolderPath: (parentId, path, loc = "") =>
    request(withLoc("/api/folders/ensure", loc), {
      method: "POST",
      body: JSON.stringify({ parentId, path }),
    }),

  downloadZip: async (ids, loc = "") => {
    const res = await fetch(withLoc("/api/download/zip", loc), {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ ids }),
    });
    if (!res.ok) {
      const data = await res.json().catch(() => ({}));
      throw new Error(data.error || `ZIP download failed (${res.status})`);
    }
    const blob = await res.blob();
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `vaultdrive-${Date.now()}.zip`;
    document.body.appendChild(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 5000);
  },

  getInsights: (refresh = false) =>
    request(`/api/insights${refresh ? "?refresh=1" : ""}`),

  updateFileContent: (id, content, loc = "") =>
    request(withLoc(`/api/files/${encodeURIComponent(id)}/content`, loc), {
      method: "PUT",
      body: JSON.stringify({ content }),
    }),

  listFavorites: () => request("/api/favorites"),
  addFavorite: (id) =>
    request(`/api/favorites/${encodeURIComponent(id)}`, { method: "POST" }),
  removeFavorite: (id) =>
    request(`/api/favorites/${encodeURIComponent(id)}`, { method: "DELETE" }),

  listSessions: () => request("/api/vault/sessions"),
  revokeSession: (id) =>
    request(`/api/vault/sessions/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
  setAutoLock: (minutes) =>
    request("/api/vault/autolock", {
      method: "POST",
      body: JSON.stringify({ minutes }),
    }),

  createShare: (fileId, ttlHours = 24, maxDownloads = 0, locationId = "") =>
    request("/api/shares", {
      method: "POST",
      body: JSON.stringify({
        fileId,
        locationId,
        ttlHours,
        maxDownloads,
        plain: plainMode,
      }),
    }),
  listShares: () => request("/api/shares"),
  revokeShare: (token) =>
    request(`/api/shares/${encodeURIComponent(token)}`, { method: "DELETE" }),

  subtitleUrl: (id, loc = "") =>
    withLoc(`/api/subtitles/${encodeURIComponent(id)}`, loc),

  moveFile: (id, newParentId, loc = "") =>
    request(withLoc(`/api/files/${encodeURIComponent(id)}/move`, loc), {
      method: "POST",
      body: JSON.stringify({ newParentId }),
    }),

  listTrash: (loc = "") => request(withLoc("/api/trash", loc)),

  restoreTrash: (id, loc = "") =>
    request(withLoc(`/api/trash/${encodeURIComponent(id)}/restore`, loc), {
      method: "POST",
    }),

  deleteTrashPermanent: (id, loc = "") =>
    request(withLoc(`/api/trash/${encodeURIComponent(id)}`, loc), {
      method: "DELETE",
    }),

  createFolder: (parentId, name, loc = "", plainOverride = undefined) => {
    const params = [];
    if (loc && loc !== "primary") params.push(`loc=${encodeURIComponent(loc)}`);
    const usePlain = plainOverride !== undefined ? plainOverride : plainMode;
    if (usePlain) params.push("plain=1");
    const url = params.length
      ? `/api/folders?${params.join("&")}`
      : "/api/folders";
    return request(url, {
      method: "POST",
      body: JSON.stringify({ parentId, name }),
    });
  },

  uploadFiles: async (parentId, files, onProgress, loc = "") => {
    const CHUNK_SIZE = 32 * 1024 * 1024; // 32 MiB chunks stay well under Cloudflare Tunnel's 100 MB request cap
    const fileArr = Array.from(files);
    const totalBytes = fileArr.reduce((acc, f) => acc + f.size, 0) || 1;
    let uploadedBytes = 0;
    const results = [];

    for (const file of fileArr) {
      if (file.size <= CHUNK_SIZE) {
        await new Promise((resolve, reject) => {
          const form = new FormData();
          form.append("file", file, file.name);
          const xhr = new XMLHttpRequest();
          const params = parentId
            ? `?parentId=${encodeURIComponent(parentId)}`
            : "";
          xhr.open("POST", withLoc(`/api/upload${params}`, loc));
          xhr.upload.onprogress = (ev) => {
            if (ev.lengthComputable && onProgress) {
              const cur = uploadedBytes + ev.loaded;
              onProgress(
                Math.min(100, Math.round((cur / totalBytes) * 100)),
                cur,
                totalBytes,
              );
            }
          };
          xhr.onload = () => {
            try {
              const data = JSON.parse(xhr.responseText || "{}");
              if (xhr.status >= 200 && xhr.status < 300) {
                results.push(...(data.uploaded || []));
                resolve();
              } else {
                reject(
                  new Error(data.error || `Upload failed (${xhr.status})`),
                );
              }
            } catch {
              reject(new Error(`Upload failed (${xhr.status})`));
            }
          };
          xhr.onerror = () => reject(new Error("Network error during upload"));
          xhr.send(form);
        });
        uploadedBytes += file.size;
      } else {
        const { uploadId } = await request(
          withLoc("/api/upload/session", loc),
          {
            method: "POST",
            body: JSON.stringify({
              parentId,
              filename: file.name,
              size: file.size,
            }),
          },
        );
        for (let offset = 0; offset < file.size; offset += CHUNK_SIZE) {
          const slice = file.slice(
            offset,
            Math.min(offset + CHUNK_SIZE, file.size),
          );
          const res = await fetch(
            `/api/upload/session/${encodeURIComponent(uploadId)}`,
            {
              method: "POST",
              credentials: "same-origin",
              headers: { "Content-Type": "application/octet-stream" },
              body: slice,
            },
          );
          if (!res.ok) {
            const errBody = await res.json().catch(() => ({}));
            throw new Error(
              errBody.error || `Chunk upload failed (${res.status})`,
            );
          }
          uploadedBytes += slice.size;
          if (onProgress) {
            onProgress(
              Math.min(100, Math.round((uploadedBytes / totalBytes) * 100)),
              uploadedBytes,
              totalBytes,
            );
          }
        }
        const item = await request(
          `/api/upload/session/${encodeURIComponent(uploadId)}/finish`,
          {
            method: "POST",
          },
        );
        results.push(item);
      }
    }
    return { uploaded: results };
  },

  streamUrl: (id, download = false, loc = "") => {
    let u = `/api/stream/${encodeURIComponent(id)}`;
    if (download) u += "?download=1";
    return withLoc(u, loc);
  },

  renameFile: (id, name, loc = "") =>
    request(withLoc(`/api/files/${encodeURIComponent(id)}`, loc), {
      method: "PATCH",
      body: JSON.stringify({ name }),
    }),

  deleteFile: (id, loc = "") =>
    request(withLoc(`/api/files/${encodeURIComponent(id)}`, loc), {
      method: "DELETE",
    }),
};

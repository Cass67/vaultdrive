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

export const api = {
  getStatus: () => request("/api/status"),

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
  ) => {
    const params = new URLSearchParams();
    if (parentId) params.set("parentId", parentId);
    if (q) params.set("q", q);
    if (view) params.set("view", view);
    if (globalSearch) params.set("global", "1");
    if (refresh) params.set("refresh", "1");
    return request(`/api/files?${params.toString()}`);
  },

  ensureFolderPath: (parentId, path) =>
    request("/api/folders/ensure", {
      method: "POST",
      body: JSON.stringify({ parentId, path }),
    }),

  downloadZip: async (ids) => {
    const res = await fetch("/api/download/zip", {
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

  updateFileContent: (id, content) =>
    request(`/api/files/${encodeURIComponent(id)}/content`, {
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

  createShare: (fileId, ttlHours = 24, maxDownloads = 0) =>
    request("/api/shares", {
      method: "POST",
      body: JSON.stringify({ fileId, ttlHours, maxDownloads }),
    }),
  listShares: () => request("/api/shares"),
  revokeShare: (token) =>
    request(`/api/shares/${encodeURIComponent(token)}`, { method: "DELETE" }),

  subtitleUrl: (id) => `/api/subtitles/${encodeURIComponent(id)}`,

  moveFile: (id, newParentId) =>
    request(`/api/files/${encodeURIComponent(id)}/move`, {
      method: "POST",
      body: JSON.stringify({ newParentId }),
    }),

  listTrash: () => request("/api/trash"),

  restoreTrash: (id) =>
    request(`/api/trash/${encodeURIComponent(id)}/restore`, { method: "POST" }),

  deleteTrashPermanent: (id) =>
    request(`/api/trash/${encodeURIComponent(id)}`, { method: "DELETE" }),

  createFolder: (parentId, name) =>
    request("/api/folders", {
      method: "POST",
      body: JSON.stringify({ parentId, name }),
    }),

  uploadFiles: async (parentId, files, onProgress) => {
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
          xhr.open("POST", `/api/upload${params}`);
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
        const { uploadId } = await request("/api/upload/session", {
          method: "POST",
          body: JSON.stringify({
            parentId,
            filename: file.name,
            size: file.size,
          }),
        });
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

  streamUrl: (id, download = false) =>
    `/api/stream/${encodeURIComponent(id)}${download ? "?download=1" : ""}`,

  renameFile: (id, name) =>
    request(`/api/files/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify({ name }),
    }),

  deleteFile: (id) =>
    request(`/api/files/${encodeURIComponent(id)}`, { method: "DELETE" }),

  megaLogin: (email, password, mfaCode = "") =>
    request("/api/migrate/mega/login", {
      method: "POST",
      body: JSON.stringify({ email, password, mfaCode }),
    }),

  megaLogout: () => request("/api/migrate/mega/logout", { method: "POST" }),

  megaTree: (parentId = "") => {
    const q = parentId ? `?parentId=${encodeURIComponent(parentId)}` : "";
    return request(`/api/migrate/mega/tree${q}`);
  },

  startMigration: (
    megaFolderId = "",
    driveDestFolderId = "",
    megaNodeIds = [],
  ) =>
    request("/api/migrate/start", {
      method: "POST",
      body: JSON.stringify({ megaFolderId, driveDestFolderId, megaNodeIds }),
    }),

  cancelMigration: () => request("/api/migrate/cancel", { method: "POST" }),

  subscribeMigration: (onMessage) => {
    const es = new EventSource("/api/migrate/events");
    es.onmessage = (ev) => {
      try {
        onMessage(JSON.parse(ev.data));
      } catch {}
    };
    return () => es.close();
  },
};

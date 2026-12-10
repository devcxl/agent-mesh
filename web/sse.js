// SSE client for the Hub session stream.
//
// The Hub authenticates HTTP streams with a Bearer header, which native
// EventSource cannot send. This client therefore implements the same SSE wire
// format over fetch()/ReadableStream while preserving Last-Event-ID resume
// semantics and automatic reconnect with capped exponential backoff.

export class SessionStream {
  constructor(options) {
    this.sessionId = options.sessionId;
    this.workspaceId = options.workspaceId || "";
    this.getToken = options.getToken;
    this.onEvent = options.onEvent || (() => {});
    this.onStatus = options.onStatus || (() => {});
    this.onError = options.onError || (() => {});
    this.onUnauthorized = options.onUnauthorized || (async () => false);

    this.lastEventId = "";
    this.controller = null;
    this.stopped = false;
    this.attempt = 0;
    this.retryTimer = null;
  }

  start() {
    this.stopped = false;
    this.attempt = 0;
    this._connect(true);
    return this;
  }

  stop() {
    this.stopped = true;
    if (this.retryTimer) {
      clearTimeout(this.retryTimer);
      this.retryTimer = null;
    }
    if (this.controller) {
      this.controller.abort();
      this.controller = null;
    }
    this.onStatus("disconnected");
  }

  async _connect(fresh) {
    if (this.stopped) return;
    const controller = new AbortController();
    this.controller = controller;
    this.onStatus(fresh && this.attempt === 0 ? "connecting" : "reconnecting");

    const params = new URLSearchParams();
    if (this.lastEventId) {
      params.set("last_event_id", this.lastEventId);
    }
    const query = params.toString() ? `?${params.toString()}` : "";
    const url = `/v1/streams/sessions/${encodeURIComponent(this.sessionId)}${query}`;

    const headers = { Accept: "text/event-stream", "Cache-Control": "no-cache" };
    const token = typeof this.getToken === "function" ? this.getToken() : "";
    if (token) headers.Authorization = `Bearer ${token}`;
    if (this.workspaceId) headers["X-Workspace-Id"] = this.workspaceId;
    if (this.lastEventId) headers["Last-Event-ID"] = this.lastEventId;

    try {
      const response = await fetch(url, {
        method: "GET",
        headers,
        credentials: "same-origin",
        cache: "no-store",
        signal: controller.signal,
      });

      if (response.status === 401 && (await this.onUnauthorized())) {
        this._scheduleReconnect(0);
        return;
      }
      // A missing or forbidden stream cannot recover by retrying, and looping
      // forever would hammer the Hub. Stop and surface the error.
      if (response.status === 403 || response.status === 404) {
        this.stopped = true;
        this.onStatus("disconnected");
        this.onError(new Error(`stream HTTP ${response.status}`));
        return;
      }
      if (!response.ok) {
        const detail = (await response.text().catch(() => "")).slice(0, 240);
        throw new Error(`stream HTTP ${response.status}${detail ? `: ${detail}` : ""}`);
      }
      if (!response.body) {
        throw new Error("streaming is not supported by this browser");
      }

      this.attempt = 0;
      this.onStatus("live");
      await this._consume(response.body, controller.signal);
      if (!this.stopped) {
        this.onStatus("reconnecting");
        this._scheduleReconnect();
      }
    } catch (err) {
      if (this.stopped || controller.signal.aborted) return;
      this.onStatus("reconnecting");
      this.onError(err);
      this._scheduleReconnect();
    } finally {
      if (this.controller === controller) this.controller = null;
    }
  }

  async _consume(body, signal) {
    const reader = body.getReader();
    const decoder = new TextDecoder();
    let buffer = "";
    try {
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        buffer += decoder.decode(value, { stream: true });
        buffer = buffer.replace(/\r\n/g, "\n").replace(/\r/g, "\n");
        let boundary = buffer.indexOf("\n\n");
        while (boundary >= 0) {
          const block = buffer.slice(0, boundary);
          buffer = buffer.slice(boundary + 2);
          this._dispatch(block);
          boundary = buffer.indexOf("\n\n");
        }
      }
    } finally {
      reader.releaseLock();
      if (signal.aborted) throw new DOMException("aborted", "AbortError");
    }
  }

  _dispatch(block) {
    if (!block || block.startsWith(":")) return;
    let eventName = "message";
    let eventId = "";
    const dataLines = [];
    for (const line of block.split("\n")) {
      if (!line || line.startsWith(":")) continue;
      const colon = line.indexOf(":");
      const field = colon >= 0 ? line.slice(0, colon) : line;
      let value = colon >= 0 ? line.slice(colon + 1) : "";
      if (value.startsWith(" ")) value = value.slice(1);
      if (field === "event") eventName = value;
      else if (field === "id") eventId = value;
      else if (field === "data") dataLines.push(value);
    }

    let envelope = null;
    if (dataLines.length > 0) {
      try {
        envelope = JSON.parse(dataLines.join("\n"));
      } catch {
        return;
      }
    }
    const kind = (envelope && envelope.kind) || eventName;
    // Heartbeats carry a synthetic "0:hb" id. Applying it as Last-Event-ID
    // would rewind the cursor to zero and replay the whole stream on reconnect.
    if (kind === "heartbeat") return;
    if (eventId) this.lastEventId = eventId;
    if (!envelope) return;

    this.onEvent({
      kind,
      eventName,
      eventId,
      payload: envelope.payload,
      envelope,
    });
  }

  _scheduleReconnect(overrideDelay) {
    if (this.stopped) return;
    if (this.retryTimer) clearTimeout(this.retryTimer);
    const base = 800 * 2 ** Math.min(this.attempt, 4);
    const jitter = Math.floor(Math.random() * 400);
    const delay = overrideDelay !== undefined ? overrideDelay : Math.min(base + jitter, 15000);
    this.attempt += 1;
    this.retryTimer = setTimeout(() => {
      this.retryTimer = null;
      this._connect(false);
    }, delay);
  }
}

// BoardStream keeps the workspace board in sync over the same SSE endpoint
// the desktop uses. Events only signal that the authoritative board changed;
// the view refetches GetBoard/ListTasks (which carry the rich fields the
// compact snapshot omits).
export class BoardStream {
  constructor(options) {
    this.workspaceId = options.workspaceId;
    this.getToken = options.getToken || (() => "");
    this.onEvent = options.onEvent || (() => {});
    this.onStatus = options.onStatus || (() => {});
    this.onError = options.onError || (() => {});
    this.onUnauthorized = options.onUnauthorized || (async () => false);

    this.lastEventId = "";
    this.controller = null;
    this.stopped = false;
    this.attempt = 0;
    this.retryTimer = null;
  }

  start() {
    this.stopped = false;
    this.attempt = 0;
    this._connect();
    return this;
  }

  stop() {
    this.stopped = true;
    if (this.retryTimer) {
      clearTimeout(this.retryTimer);
      this.retryTimer = null;
    }
    if (this.controller) {
      this.controller.abort();
      this.controller = null;
    }
    this.onStatus("disconnected");
  }

  async _connect() {
    if (this.stopped) return;
    const controller = new AbortController();
    this.controller = controller;
    this.onStatus(this.attempt === 0 ? "connecting" : "reconnecting");

    const url = `/v1/streams/workspaces/${encodeURIComponent(this.workspaceId)}/board`;
    const headers = { Accept: "text/event-stream", "Cache-Control": "no-cache" };
    const token = typeof this.getToken === "function" ? this.getToken() : "";
    if (token) headers.Authorization = `Bearer ${token}`;
    if (this.lastEventId) headers["Last-Event-ID"] = this.lastEventId;

    try {
      const response = await fetch(url, {
        method: "GET",
        headers,
        credentials: "same-origin",
        cache: "no-store",
        signal: controller.signal,
      });
      if (response.status === 401 && (await this.onUnauthorized())) {
        this._scheduleReconnect(0);
        return;
      }
      // Forbidden/not found will not recover by retrying.
      if (response.status === 403 || response.status === 404) {
        this.stopped = true;
        this.onStatus("disconnected");
        this.onError(new Error(`board stream HTTP ${response.status}`));
        return;
      }
      if (!response.ok) {
        throw new Error(`board stream HTTP ${response.status}`);
      }
      if (!response.body) throw new Error("streaming is not supported by this browser");

      this.attempt = 0;
      this.onStatus("live");
      await this._consume(response.body, controller.signal);
      if (!this.stopped) {
        this.onStatus("reconnecting");
        this._scheduleReconnect();
      }
    } catch (err) {
      if (this.stopped || controller.signal.aborted) return;
      this.onStatus("reconnecting");
      this.onError(err);
      this._scheduleReconnect();
    } finally {
      if (this.controller === controller) this.controller = null;
    }
  }

  async _consume(body, signal) {
    const reader = body.getReader();
    const decoder = new TextDecoder();
    let buffer = "";
    try {
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        buffer += decoder.decode(value, { stream: true });
        buffer = buffer.replace(/\r\n/g, "\n").replace(/\r/g, "\n");
        let boundary = buffer.indexOf("\n\n");
        while (boundary >= 0) {
          const block = buffer.slice(0, boundary);
          buffer = buffer.slice(boundary + 2);
          this._dispatch(block);
          boundary = buffer.indexOf("\n\n");
        }
      }
    } finally {
      reader.releaseLock();
      if (signal.aborted) throw new DOMException("aborted", "AbortError");
    }
  }

  _dispatch(block) {
    if (!block || block.startsWith(":")) return;
    let eventName = "message";
    let eventId = "";
    const dataLines = [];
    for (const line of block.split("\n")) {
      if (!line || line.startsWith(":")) continue;
      const colon = line.indexOf(":");
      const field = colon >= 0 ? line.slice(0, colon) : line;
      let value = colon >= 0 ? line.slice(colon + 1) : "";
      if (value.startsWith(" ")) value = value.slice(1);
      if (field === "event") eventName = value;
      else if (field === "id") eventId = value;
      else if (field === "data") dataLines.push(value);
    }
    let envelope = null;
    if (dataLines.length > 0) {
      try {
        envelope = JSON.parse(dataLines.join("\n"));
      } catch {
        return;
      }
    }
    const kind = (envelope && envelope.kind) || eventName;
    if (kind === "heartbeat") return;
    if (eventId) this.lastEventId = eventId;
    if (!envelope) return;
    this.onEvent({ kind, eventName, eventId, payload: envelope.payload, envelope });
  }

  _scheduleReconnect(overrideDelay) {
    if (this.stopped) return;
    if (this.retryTimer) clearTimeout(this.retryTimer);
    const base = 800 * 2 ** Math.min(this.attempt, 4);
    const jitter = Math.floor(Math.random() * 400);
    const delay = overrideDelay !== undefined ? overrideDelay : Math.min(base + jitter, 15000);
    this.attempt += 1;
    this.retryTimer = setTimeout(() => {
      this.retryTimer = null;
      this._connect();
    }, delay);
  }
}

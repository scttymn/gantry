const WS_CONNECTING = 0
const WS_OPEN = 1

const DEFAULT_INITIAL_DELAY_MS = 1000
const DEFAULT_MAX_DELAY_MS = 30000
const DEFAULT_BACKOFF_FACTOR = 2
const DEFAULT_JITTER = 0.2
const DEFAULT_STALE_AFTER_MS = 75000
const DEFAULT_TERMINAL_CODES = [1008]

export function resolveWebSocketURL(rawUrl, locationObj = globalThis.location) {
  const input = typeof rawUrl === "string" ? rawUrl.trim() : ""
  if (!input) {
    throw new Error("connectWebSocket requires a non-empty url")
  }
  if (/^wss?:\/\//i.test(input)) {
    return input
  }
  const baseHref = locationObj?.href
  const parsed = baseHref ? new URL(input, baseHref) : new URL(input)
  if (parsed.protocol === "https:") {
    parsed.protocol = "wss:"
  } else if (parsed.protocol === "http:") {
    parsed.protocol = "ws:"
  }
  return parsed.toString()
}

function normalizeTerminalCodes(codes) {
  if (codes === undefined) {
    return new Set(DEFAULT_TERMINAL_CODES)
  }
  if (!codes) {
    return new Set()
  }
  return new Set(codes)
}

function normalizePositive(value, fallback) {
  const n = Number(value)
  return Number.isFinite(n) && n > 0 ? n : fallback
}

function normalizeNonNegative(value, fallback) {
  if (value === undefined) return fallback
  if (value === null || value === false) return 0
  const n = Number(value)
  return Number.isFinite(n) ? Math.max(0, n) : fallback
}

function clampJitter(value) {
  if (value === undefined) return DEFAULT_JITTER
  const n = Number(value)
  if (!Number.isFinite(n)) return DEFAULT_JITTER
  return Math.min(1, Math.max(0, n))
}

function isBinaryPayload(payload) {
  if (payload instanceof ArrayBuffer || ArrayBuffer.isView(payload)) {
    return true
  }
  return typeof Blob !== "undefined" && payload instanceof Blob
}

function isPermanentWebSocketError(err) {
  return err?.name === "SyntaxError" || err?.name === "SecurityError"
}

function connectManagedWebSocket(url, options = {}, hooks = {}) {
  const locationObj = options.location ?? globalThis.location
  const resolvedUrl = resolveWebSocketURL(url, locationObj)

  const WebSocketImpl = options.WebSocket ?? globalThis.WebSocket
  const win = options.window ?? globalThis.window
  const doc = options.document ?? globalThis.document
  const scheduleTimer = options.setTimeout ?? ((fn, ms) => globalThis.setTimeout(fn, ms))
  const cancelTimer = options.clearTimeout ?? ((id) => globalThis.clearTimeout(id))
  const now = options.now ?? (() => Date.now())
  const random = options.random ?? Math.random

  const initialDelayMs = normalizePositive(options.initialDelayMs, DEFAULT_INITIAL_DELAY_MS)
  const maxDelayMs = Math.max(initialDelayMs, normalizePositive(options.maxDelayMs, DEFAULT_MAX_DELAY_MS))
  const backoffFactor = Math.max(1, normalizePositive(options.backoffFactor, DEFAULT_BACKOFF_FACTOR))
  const jitter = clampJitter(options.jitter)
  const staleAfterMs = normalizeNonNegative(options.staleAfterMs, DEFAULT_STALE_AFTER_MS)
  const pauseWhenHiddenMs = normalizeNonNegative(options.pauseWhenHiddenMs, 0)
  const terminalCodes = normalizeTerminalCodes(options.terminalCodes)
  const resetBackoffOn = options.resetBackoffOn === "message" ? "message" : "open"

  const listeners = new AbortController()

  let state = "waiting"
  let socket = null
  let retryTimer = null
  let hiddenPauseTimer = null
  let attempt = 0
  let hasConnectedOnce = false
  let connectStartedAt = 0
  let lastActivityAt = 0

  function clearRetryTimer() {
    if (retryTimer !== null) {
      cancelTimer(retryTimer)
      retryTimer = null
    }
  }

  function clearHiddenPauseTimer() {
    if (hiddenPauseTimer !== null) {
      cancelTimer(hiddenPauseTimer)
      hiddenPauseTimer = null
    }
  }

  function nextDelayMs() {
    const base = Math.min(maxDelayMs, initialDelayMs * Math.pow(backoffFactor, attempt))
    attempt += 1
    if (jitter === 0) {
      return Math.round(base)
    }
    const spread = 1 - jitter + random() * jitter
    return Math.min(maxDelayMs, Math.max(0, Math.round(base * spread)))
  }

  function detachSocket(code, reason) {
    const ws = socket
    if (!ws) return
    socket = null
    hooks.onSocketDetach?.(ws)
    if (code !== undefined) {
      try {
        if (reason !== undefined) {
          ws.close(code, reason)
        } else {
          ws.close(code)
        }
        return
      } catch {}
    }
    try {
      ws.close()
    } catch {}
  }

  function scheduleReconnect() {
    if (state === "closed" || state === "paused") return
    clearRetryTimer()
    state = "waiting"
    const delay = nextDelayMs()
    retryTimer = scheduleTimer(() => {
      retryTimer = null
      if (state !== "waiting") return
      openSocket()
    }, delay)
  }

  function stopClient() {
    state = "closed"
    clearRetryTimer()
    clearHiddenPauseTimer()
    listeners.abort()
  }

  function stopPermanently(closeCode, closeReason) {
    if (state === "closed") return
    stopClient()
    detachSocket(closeCode, closeReason)
  }

  function openSocket() {
    if (state === "closed") return
    clearRetryTimer()
    state = "connecting"
    connectStartedAt = now()
    detachSocket()
    if (state === "closed" || socket !== null) return

    let ws
    try {
      ws = new WebSocketImpl(resolvedUrl)
    } catch (err) {
      if (isPermanentWebSocketError(err)) {
        const reason = err?.message ?? ""
        const closeEvent = { type: "close", code: 0, reason, wasClean: false, error: err }
        stopClient()
        options.onError?.(err)
        options.onClose?.(closeEvent, { terminal: true, code: 0, reason })
        options.onUnavailable?.(closeEvent)
        return
      }
      scheduleReconnect()
      options.onError?.(err)
      return
    }

    socket = ws
    hooks.onSocketCreate?.(ws)
    if (ws !== socket || state === "closed") return

    ws.addEventListener("open", (event) => {
      if (ws !== socket || state === "closed") return
      state = "open"
      lastActivityAt = now()
      const isReconnect = hasConnectedOnce
      hasConnectedOnce = true
      if (resetBackoffOn === "open") {
        attempt = 0
      }
      hooks.onSocketOpen?.(ws)
      if (ws !== socket || state === "closed") return
      options.onOpen?.(isReconnect, event)
    })

    ws.addEventListener("message", (event) => {
      if (ws !== socket || state === "closed") return
      lastActivityAt = now()
      attempt = 0
      hooks.onSocketMessage?.(ws, event)
      if (ws !== socket || state === "closed") return
      options.onMessage?.(event)
    })

    ws.addEventListener("error", (event) => {
      if (ws !== socket || state === "closed") return
      options.onError?.(event)
    })

    ws.addEventListener("close", (event) => {
      if (ws !== socket || state === "closed") return
      socket = null

      const code = event?.code
      const reason = event?.reason ?? ""
      const terminal = terminalCodes.has(code)

      if (terminal) {
        stopClient()
        hooks.onSocketDetach?.(ws)
        options.onClose?.(event, { terminal: true, code, reason })
        options.onUnavailable?.(event)
        return
      }

      scheduleReconnect()
      hooks.onSocketDetach?.(ws)
      options.onClose?.(event, { terminal: false, code, reason })
    })
  }

  function pauseForHidden() {
    hiddenPauseTimer = null
    if (state === "closed" || !doc?.hidden) return
    state = "paused"
    clearRetryTimer()
    detachSocket()
  }

  function scheduleHiddenPause() {
    if (pauseWhenHiddenMs <= 0 || state === "closed" || state === "paused" || hiddenPauseTimer !== null) {
      return
    }
    hiddenPauseTimer = scheduleTimer(pauseForHidden, pauseWhenHiddenMs)
  }

  function recoverConnection() {
    if (state === "closed" || state === "paused") return

    if (state === "waiting") {
      attempt = 0
      openSocket()
      return
    }

    if (state === "open") {
      const notOpen = !socket || socket.readyState !== WS_OPEN
      const stale = staleAfterMs > 0 && now() - lastActivityAt >= staleAfterMs
      if (notOpen || stale) {
        attempt = 0
        openSocket()
      }
      return
    }

    if (state === "connecting") {
      const notConnecting = !socket || socket.readyState !== WS_CONNECTING
      const stuck = staleAfterMs > 0 && now() - connectStartedAt >= staleAfterMs
      if (notConnecting || stuck) {
        attempt = 0
        openSocket()
      }
    }
  }

  function onVisibilityChange() {
    if (state === "closed") return
    if (doc?.hidden) {
      scheduleHiddenPause()
      return
    }
    clearHiddenPauseTimer()
    if (state === "paused") {
      attempt = 0
      openSocket()
      return
    }
    recoverConnection()
  }

  function onOnline() {
    if (state === "closed" || state === "paused") return
    recoverConnection()
  }

  doc?.addEventListener?.("visibilitychange", onVisibilityChange, { signal: listeners.signal })
  win?.addEventListener?.("online", onOnline, { signal: listeners.signal })

  openSocket()
  if (doc?.hidden) {
    scheduleHiddenPause()
  }

  return {
    send(payload) {
      if (state !== "open" || !socket || socket.readyState !== WS_OPEN) {
        return false
      }
      const wire = typeof payload === "string" || isBinaryPayload(payload) ? payload : JSON.stringify(payload)
      try {
        socket.send(wire)
        return true
      } catch {
        return false
      }
    },
    isOpen() {
      return state === "open" && socket !== null && socket.readyState === WS_OPEN
    },
    reconnect() {
      if (state === "closed") return
      clearHiddenPauseTimer()
      attempt = 0
      openSocket()
      if (doc?.hidden) {
        scheduleHiddenPause()
      }
    },
    close(code, reason) {
      stopPermanently(code, reason)
    },
  }
}

export function connectWebSocket(url, options = {}) {
  return connectManagedWebSocket(url, options)
}

export function connectTurboStream(url, options = {}) {
  let attachedSocket = null

  function resolveTurbo() {
    return options.turbo ?? globalThis.Turbo
  }

  function attach(ws) {
    if (!ws || attachedSocket === ws) return false
    detach(attachedSocket)
    const turbo = resolveTurbo()
    if (turbo && typeof turbo.connectStreamSource === "function") {
      attachedSocket = ws
      try {
        turbo.connectStreamSource(ws)
      } catch (err) {
        if (attachedSocket === ws) attachedSocket = null
        throw err
      }
      return true
    }
    return false
  }

  function onSocketMessage(ws, event) {
    if (!attach(ws)) return
    if (typeof event?.data === "string") {
      resolveTurbo()?.renderStreamMessage?.(event.data)
    }
  }

  function detach(ws) {
    if (!ws || attachedSocket !== ws) return
    attachedSocket = null
    const turbo = resolveTurbo()
    if (turbo && typeof turbo.disconnectStreamSource === "function") {
      turbo.disconnectStreamSource(ws)
    }
  }

  return connectManagedWebSocket(url, options, {
    onSocketCreate: attach,
    onSocketOpen: attach,
    onSocketMessage,
    onSocketDetach: detach,
  })
}

function parseTerminalCodesAttr(value) {
  if (value === null) return undefined
  const trimmed = value.trim()
  if (trimmed === "" || trimmed.toLowerCase() === "none") return []
  const codes = []
  for (const part of trimmed.split(",")) {
    const n = Number(part.trim())
    if (Number.isInteger(n) && n > 0) {
      codes.push(n)
    }
  }
  return codes.length > 0 ? codes : undefined
}

function parseNonNegativeAttr(value) {
  if (value === null || value.trim() === "") return undefined
  const n = Number(value)
  return Number.isFinite(n) && n >= 0 ? n : undefined
}

function parsePositiveAttr(value) {
  if (value === null || value.trim() === "") return undefined
  const n = Number(value)
  return Number.isFinite(n) && n > 0 ? n : undefined
}

function emitElementEvent(element, type, detail) {
  if (typeof CustomEvent === "function") {
    element.dispatchEvent(new CustomEvent(type, { bubbles: true, detail }))
    return
  }
  element.dispatchEvent({ type, bubbles: true, detail })
}

export function defineTurboStreamSourceElement({
  HTMLElement: BaseElement = globalThis.HTMLElement ?? class {},
  defaults = {},
} = {}) {
  return class GantryTurboStreamSourceElement extends BaseElement {
    static observedAttributes = [
      "src",
      "terminal-codes",
      "stale-after-ms",
      "pause-when-hidden-ms",
      "initial-delay-ms",
      "max-delay-ms",
      "backoff-factor",
      "jitter",
    ]

    #connection = null
    #started = false
    #reconnectQueued = false
    #lifecycleVersion = 0

    get src() {
      return this.getAttribute("src") ?? ""
    }

    set src(value) {
      if (value) {
        this.setAttribute("src", String(value))
      } else {
        this.removeAttribute("src")
      }
    }

    connectedCallback() {
      this.#started = true
      if (this.#connection) return
      this.#lifecycleVersion += 1
      this.#reconnectQueued = false
      this.#connect()
    }

    connectedMoveCallback() {}

    disconnectedCallback() {
      this.#started = false
      this.#lifecycleVersion += 1
      this.#reconnectQueued = false
      this.#disconnect()
    }

    attributeChangedCallback(_name, oldValue, newValue) {
      if (oldValue === newValue || !this.#started || !this.isConnected) return
      if (this.#reconnectQueued) return
      this.#reconnectQueued = true
      const version = this.#lifecycleVersion
      queueMicrotask(() => {
        if (version !== this.#lifecycleVersion) return
        this.#reconnectQueued = false
        if (!this.#started || !this.isConnected) return
        this.#lifecycleVersion += 1
        this.#disconnect()
        this.#connect()
      })
    }

    #connect() {
      const src = this.getAttribute("src")?.trim()
      if (!src) return

      const version = this.#lifecycleVersion
      const options = { ...defaults }

      const terminalCodes = parseTerminalCodesAttr(this.getAttribute("terminal-codes"))
      if (terminalCodes !== undefined) options.terminalCodes = terminalCodes

      const staleAfterMs = parseNonNegativeAttr(this.getAttribute("stale-after-ms"))
      if (staleAfterMs !== undefined) options.staleAfterMs = staleAfterMs

      const pauseWhenHiddenMs = parseNonNegativeAttr(this.getAttribute("pause-when-hidden-ms"))
      if (pauseWhenHiddenMs !== undefined) options.pauseWhenHiddenMs = pauseWhenHiddenMs

      const initialDelayMs = parsePositiveAttr(this.getAttribute("initial-delay-ms"))
      if (initialDelayMs !== undefined) options.initialDelayMs = initialDelayMs

      const maxDelayMs = parsePositiveAttr(this.getAttribute("max-delay-ms"))
      if (maxDelayMs !== undefined) options.maxDelayMs = maxDelayMs

      const backoffFactor = parsePositiveAttr(this.getAttribute("backoff-factor"))
      if (backoffFactor !== undefined) options.backoffFactor = backoffFactor

      const jitter = parseNonNegativeAttr(this.getAttribute("jitter"))
      if (jitter !== undefined) options.jitter = jitter

      options.onOpen = (isReconnect, event) => {
        if (version !== this.#lifecycleVersion) return
        defaults.onOpen?.(isReconnect, event)
        if (version !== this.#lifecycleVersion) return
        emitElementEvent(this, "gantry:ws:open", { isReconnect })
      }
      options.onClose = (event, info) => {
        if (version !== this.#lifecycleVersion) return
        defaults.onClose?.(event, info)
        if (version !== this.#lifecycleVersion) return
        emitElementEvent(this, "gantry:ws:close", info)
      }
      options.onUnavailable = (event) => {
        if (version !== this.#lifecycleVersion) return
        defaults.onUnavailable?.(event)
        if (version !== this.#lifecycleVersion) return
        emitElementEvent(this, "gantry:ws:unavailable", {
          code: event?.code,
          reason: event?.reason ?? "",
        })
      }

      const connection = connectTurboStream(src, options)
      if (version !== this.#lifecycleVersion || !this.isConnected || !this.#started) {
        connection.close()
        return
      }
      this.#connection = connection
    }

    #disconnect() {
      const connection = this.#connection
      if (!connection) return
      this.#connection = null
      connection.close()
    }
  }
}

export const GantryTurboStreamSourceElement = defineTurboStreamSourceElement()

if (typeof customElements !== "undefined" && !customElements.get("gantry-turbo-stream-source")) {
  customElements.define("gantry-turbo-stream-source", GantryTurboStreamSourceElement)
}

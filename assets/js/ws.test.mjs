import test from "node:test"
import assert from "node:assert/strict"

import {
  connectWebSocket,
  connectTurboStream,
  resolveWebSocketURL,
  defineTurboStreamSourceElement,
} from "./ws.js"

class FakeEventTarget {
  constructor() {
    this.listeners = new Map()
  }

  addEventListener(type, listener, options) {
    const signal = typeof options === "object" && options !== null ? options.signal : undefined
    if (signal?.aborted) return
    let set = this.listeners.get(type)
    if (!set) {
      set = new Set()
      this.listeners.set(type, set)
    }
    set.add(listener)
    if (signal) {
      signal.addEventListener("abort", () => this.removeEventListener(type, listener), { once: true })
    }
  }

  removeEventListener(type, listener) {
    const set = this.listeners.get(type)
    if (!set) return
    set.delete(listener)
    if (set.size === 0) this.listeners.delete(type)
  }

  dispatchEvent(event) {
    const set = this.listeners.get(event.type)
    if (!set) return true
    for (const listener of [...set]) {
      listener(event)
    }
    return true
  }

  listenerCount(type) {
    if (type) return this.listeners.get(type)?.size ?? 0
    let total = 0
    for (const set of this.listeners.values()) total += set.size
    return total
  }
}

class FakeClock {
  constructor(start = 1_000_000) {
    this.time = start
    this.nextId = 1
    this.timers = new Map()
  }

  now = () => this.time

  setTimeout = (fn, delay = 0) => {
    const id = this.nextId++
    const ms = Math.max(0, Number(delay) || 0)
    this.timers.set(id, { id, fn, delay: ms, at: this.time + ms })
    return id
  }

  clearTimeout = (id) => {
    this.timers.delete(id)
  }

  pending() {
    return [...this.timers.values()].sort((a, b) => a.at - b.at || a.id - b.id)
  }

  advance(ms) {
    const target = this.time + ms
    while (true) {
      const next = this.pending()[0]
      if (!next || next.at > target) break
      this.timers.delete(next.id)
      this.time = next.at
      next.fn()
    }
    this.time = target
  }
}

function createFakeEnvironment({ href = "https://app.example.com/dashboard", hidden = false } = {}) {
  const clock = new FakeClock()
  const sockets = []
  const win = new FakeEventTarget()
  const doc = new FakeEventTarget()
  doc.hidden = hidden
  const location = new URL(href)

  class FakeWebSocket extends FakeEventTarget {
    static CONNECTING = 0
    static OPEN = 1
    static CLOSING = 2
    static CLOSED = 3

    constructor(url) {
      super()
      this.url = url
      this.readyState = FakeWebSocket.CONNECTING
      this.sent = []
      this.closeCalls = []
      sockets.push(this)
    }

    send(data) {
      if (this.readyState !== FakeWebSocket.OPEN) {
        throw new Error("socket is not open")
      }
      this.sent.push(data)
    }

    close(code, reason) {
      if (code !== undefined) {
        if (!Number.isInteger(code) || (code !== 1000 && (code < 3000 || code > 4999))) {
          throw new DOMException(`Invalid close code: ${code}`, "InvalidAccessError")
        }
      }
      if (reason !== undefined) {
        const bytes = new TextEncoder().encode(String(reason))
        if (bytes.length > 123) {
          throw new DOMException("Close reason exceeds 123 UTF-8 bytes", "SyntaxError")
        }
      }
      this.closeCalls.push({ code: code ?? 1000, reason: reason ?? "" })
      if (this.readyState === FakeWebSocket.CLOSED) return
      this.readyState = FakeWebSocket.CLOSED
    }

    emitOpen() {
      this.readyState = FakeWebSocket.OPEN
      this.dispatchEvent({ type: "open", target: this })
    }

    emitMessage(data) {
      this.dispatchEvent({ type: "message", data, target: this })
    }

    emitError(detail = {}) {
      this.dispatchEvent({ type: "error", ...detail, target: this })
    }

    emitClose(code = 1006, reason = "", wasClean = false) {
      this.readyState = FakeWebSocket.CLOSED
      this.dispatchEvent({ type: "close", code, reason, wasClean, target: this })
    }
  }

  function setHidden(value) {
    doc.hidden = value
    doc.dispatchEvent({ type: "visibilitychange" })
  }

  function emitOnline() {
    win.dispatchEvent({ type: "online" })
  }

  const baseOptions = {
    WebSocket: FakeWebSocket,
    window: win,
    document: doc,
    location,
    setTimeout: clock.setTimeout,
    clearTimeout: clock.clearTimeout,
    now: clock.now,
    random: () => 1,
  }

  return { clock, sockets, win, doc, location, FakeWebSocket, setHidden, emitOnline, baseOptions }
}

function createFakeTurbo() {
  const active = new Set()
  const events = []
  const rendered = []
  const directRendered = []
  const streamSourceMessages = []
  const listeners = new Map()
  return {
    active,
    events,
    rendered,
    directRendered,
    streamSourceMessages,
    connectStreamSource(source) {
      events.push({ type: "connect", source })
      active.add(source)
      if (!listeners.has(source) && typeof source?.addEventListener === "function") {
        const onMessage = (event) => {
          if (typeof event?.data === "string") {
            streamSourceMessages.push(event.data)
            rendered.push(event.data)
          }
        }
        listeners.set(source, onMessage)
        source.addEventListener("message", onMessage)
      }
    },
    disconnectStreamSource(source) {
      events.push({ type: "disconnect", source })
      active.delete(source)
      const onMessage = listeners.get(source)
      if (onMessage && typeof source?.removeEventListener === "function") {
        source.removeEventListener("message", onMessage)
      }
      listeners.delete(source)
    },
    renderStreamMessage(data) {
      directRendered.push(data)
      rendered.push(data)
      events.push({ type: "render", data })
    },
  }
}

test("resolveWebSocketURL converts relative, http, https, and passes ws/wss through", () => {
  assert.equal(
    resolveWebSocketURL("/ws/resources", new URL("http://localhost:8080/home")),
    "ws://localhost:8080/ws/resources",
  )
  assert.equal(
    resolveWebSocketURL("/ws/resources?room=1", new URL("https://app.example.com/home")),
    "wss://app.example.com/ws/resources?room=1",
  )
  assert.equal(
    resolveWebSocketURL("socket", new URL("https://app.example.com/rooms/abc/")),
    "wss://app.example.com/rooms/abc/socket",
  )
  assert.equal(
    resolveWebSocketURL("ws://127.0.0.1:9000/live", new URL("https://app.example.com/")),
    "ws://127.0.0.1:9000/live",
  )
  assert.equal(
    resolveWebSocketURL("wss://ws.example.com/stream", new URL("http://localhost/")),
    "wss://ws.example.com/stream",
  )
  assert.equal(
    resolveWebSocketURL("https://ws.example.com/stream", new URL("http://localhost/")),
    "wss://ws.example.com/stream",
  )
  assert.equal(
    resolveWebSocketURL("http://ws.example.com/stream", new URL("https://app.example.com/")),
    "ws://ws.example.com/stream",
  )
  assert.throws(() => resolveWebSocketURL("", new URL("https://app.example.com/")), /url/i)
})

test("exponential backoff doubles up to cap, applies jitter bounds, and resets on open", () => {
  const env = createFakeEnvironment()
  const opens = []
  const client = connectWebSocket("/ws/feed", {
    ...env.baseOptions,
    jitter: 0,
    onOpen(isReconnect) {
      opens.push(isReconnect)
    },
  })

  assert.equal(env.sockets.length, 1)
  assert.equal(env.sockets[0].url, "wss://app.example.com/ws/feed")

  const expectedDelays = [1000, 2000, 4000, 8000, 16000, 30000, 30000]
  for (let i = 0; i < expectedDelays.length; i++) {
    env.sockets[i].emitClose(1006)
    const pending = env.clock.pending()
    assert.equal(pending.length, 1)
    assert.equal(pending[0].delay, expectedDelays[i])
    env.clock.advance(expectedDelays[i] - 1)
    assert.equal(env.sockets.length, i + 1)
    env.clock.advance(1)
    assert.equal(env.sockets.length, i + 2)
  }

  const latest = env.sockets.at(-1)
  latest.emitOpen()
  assert.deepEqual(opens, [false])

  latest.emitClose(1001)
  assert.equal(env.clock.pending()[0].delay, 1000)

  env.clock.advance(1000)
  env.sockets.at(-1).emitOpen()
  assert.deepEqual(opens, [false, true])

  client.close()
})

test("jitter stays within [base*(1-jitter), base] and never exceeds maxDelayMs", () => {
  const lowEnv = createFakeEnvironment()
  const lowClient = connectWebSocket("/ws/feed", {
    ...lowEnv.baseOptions,
    initialDelayMs: 1000,
    maxDelayMs: 5000,
    jitter: 0.2,
    random: () => 0,
  })
  lowEnv.sockets[0].emitClose(1006)
  assert.equal(lowEnv.clock.pending()[0].delay, 800)
  lowEnv.clock.advance(800)
  lowEnv.sockets[1].emitClose(1006)
  assert.equal(lowEnv.clock.pending()[0].delay, 1600)
  lowEnv.clock.advance(1600)
  lowEnv.sockets[2].emitClose(1006)
  assert.equal(lowEnv.clock.pending()[0].delay, 3200)
  lowEnv.clock.advance(3200)
  lowEnv.sockets[3].emitClose(1006)
  assert.equal(lowEnv.clock.pending()[0].delay, 4000)
  lowClient.close()

  const highEnv = createFakeEnvironment()
  const highClient = connectWebSocket("/ws/feed", {
    ...highEnv.baseOptions,
    initialDelayMs: 1000,
    maxDelayMs: 5000,
    jitter: 0.2,
    random: () => 1,
  })
  for (let i = 0; i < 4; i++) {
    highEnv.sockets[i].emitClose(1006)
    const delay = highEnv.clock.pending()[0].delay
    assert.ok(delay <= 5000, `delay ${delay} exceeded maxDelayMs`)
    highEnv.clock.advance(delay)
  }
  highClient.close()
})

test("resetBackoffOn message keeps growing backoff until a message arrives", () => {
  const env = createFakeEnvironment()
  const client = connectWebSocket("/ws/room", {
    ...env.baseOptions,
    jitter: 0,
    resetBackoffOn: "message",
  })

  env.sockets[0].emitOpen()
  env.sockets[0].emitClose(1006)
  assert.equal(env.clock.pending()[0].delay, 1000)

  env.clock.advance(1000)
  env.sockets[1].emitOpen()
  env.sockets[1].emitClose(1006)
  assert.equal(env.clock.pending()[0].delay, 2000)

  env.clock.advance(2000)
  env.sockets[2].emitOpen()
  env.sockets[2].emitMessage('{"type":"welcome"}')
  env.sockets[2].emitClose(1006)
  assert.equal(env.clock.pending()[0].delay, 1000)

  client.close()
})

test("terminal close codes stop reconnecting, clean up listeners, and call onUnavailable", () => {
  const env = createFakeEnvironment()
  const closes = []
  const unavailable = []
  connectWebSocket("/ws/secure", {
    ...env.baseOptions,
    jitter: 0,
    onClose(event, info) {
      closes.push({ code: event.code, terminal: info.terminal })
    },
    onUnavailable(event) {
      unavailable.push(event.code)
    },
  })

  env.sockets[0].emitClose(1006)
  assert.deepEqual(closes, [{ code: 1006, terminal: false }])
  assert.deepEqual(unavailable, [])
  assert.equal(env.clock.pending().length, 1)

  env.clock.advance(1000)
  env.sockets[1].emitClose(1008, "session expired")
  assert.deepEqual(closes, [
    { code: 1006, terminal: false },
    { code: 1008, terminal: true },
  ])
  assert.deepEqual(unavailable, [1008])
  assert.equal(env.clock.pending().length, 0)
  assert.equal(env.doc.listenerCount(), 0)
  assert.equal(env.win.listenerCount(), 0)

  env.setHidden(true)
  env.setHidden(false)
  env.emitOnline()
  assert.equal(env.sockets.length, 2)
})

test("custom terminalCodes stop on app codes and empty terminalCodes disables terminal stop", () => {
  for (const code of [1008, 4403, 4404]) {
    const env = createFakeEnvironment()
    const unavailable = []
    connectWebSocket("/ws/room", {
      ...env.baseOptions,
      terminalCodes: [1008, 4403, 4404],
      onUnavailable(event) {
        unavailable.push(event.code)
      },
    })
    env.sockets[0].emitClose(code)
    assert.deepEqual(unavailable, [code])
    assert.equal(env.clock.pending().length, 0)
  }

  const env = createFakeEnvironment()
  const client = connectWebSocket("/ws/always", {
    ...env.baseOptions,
    terminalCodes: [],
    jitter: 0,
  })
  env.sockets[0].emitClose(1008)
  assert.equal(env.clock.pending().length, 1)
  env.clock.advance(1000)
  assert.equal(env.sockets.length, 2)
  client.close()
})

test("visibilitychange recovers dropped socket, replaces stale OPEN socket, and keeps fresh OPEN socket", () => {
  const env = createFakeEnvironment()
  const client = connectWebSocket("/ws/resources", {
    ...env.baseOptions,
    jitter: 0,
    staleAfterMs: 75_000,
  })

  env.sockets[0].emitOpen()
  env.clock.advance(10_000)
  env.setHidden(true)
  env.clock.advance(5_000)
  env.setHidden(false)
  assert.equal(env.sockets.length, 1)
  assert.equal(env.sockets[0].closeCalls.length, 0)

  env.setHidden(true)
  env.clock.advance(50_000)
  env.sockets[0].emitMessage("heartbeat")
  env.clock.advance(20_000)
  env.setHidden(false)
  assert.equal(env.sockets.length, 1)

  env.setHidden(true)
  env.clock.advance(75_000)
  env.setHidden(false)
  assert.equal(env.sockets.length, 2)
  assert.equal(env.sockets[0].closeCalls.length, 1)
  assert.equal(env.sockets[1].readyState, env.FakeWebSocket.CONNECTING)

  env.sockets[1].emitClose(1006)
  assert.equal(env.clock.pending().length, 1)
  assert.equal(env.clock.pending()[0].delay, 1000)
  env.clock.advance(100)
  env.setHidden(true)
  env.setHidden(false)
  assert.equal(env.sockets.length, 3)
  assert.equal(env.clock.pending().length, 0)

  client.close()
})

test("online recovers dropped or stale sockets, and stays paused when hidden pause is active", () => {
  const env = createFakeEnvironment()
  const client = connectWebSocket("/ws/resources", {
    ...env.baseOptions,
    jitter: 0,
    staleAfterMs: 75_000,
  })

  env.sockets[0].emitOpen()
  env.sockets[0].emitClose(1006)
  env.clock.advance(1000)
  env.sockets[1].emitClose(1006)
  assert.equal(env.clock.pending()[0].delay, 2000)

  env.emitOnline()
  assert.equal(env.sockets.length, 3)
  assert.equal(env.clock.pending().length, 0)

  env.sockets[2].emitOpen()
  env.clock.advance(80_000)
  env.emitOnline()
  assert.equal(env.sockets.length, 4)
  assert.equal(env.sockets[2].closeCalls.length, 1)
  client.close()

  const pauseEnv = createFakeEnvironment()
  const pausedClient = connectWebSocket("/ws/room", {
    ...pauseEnv.baseOptions,
    pauseWhenHiddenMs: 30_000,
  })
  pauseEnv.sockets[0].emitOpen()
  pauseEnv.setHidden(true)
  pauseEnv.clock.advance(30_000)
  assert.equal(pauseEnv.sockets[0].closeCalls.length, 1)
  pauseEnv.emitOnline()
  assert.equal(pauseEnv.sockets.length, 1)

  pauseEnv.setHidden(false)
  assert.equal(pauseEnv.sockets.length, 2)
  pausedClient.close()
})

test("pauseWhenHiddenMs closes after hidden deadline, cancels if visible early, and reopens on visible", () => {
  const env = createFakeEnvironment()
  const opens = []
  const closes = []
  const client = connectWebSocket("/ws/room", {
    ...env.baseOptions,
    pauseWhenHiddenMs: 60_000,
    onOpen(isReconnect) {
      opens.push(isReconnect)
    },
    onClose(event, info) {
      closes.push({ code: event.code, terminal: info.terminal })
    },
  })

  env.sockets[0].emitOpen()
  assert.deepEqual(opens, [false])

  env.setHidden(true)
  env.clock.advance(59_999)
  assert.equal(env.sockets[0].closeCalls.length, 0)
  env.setHidden(false)
  env.clock.advance(60_000)
  assert.equal(env.sockets[0].closeCalls.length, 0)
  assert.equal(env.sockets.length, 1)

  env.setHidden(true)
  env.clock.advance(60_000)
  assert.equal(env.sockets[0].closeCalls.length, 1)
  assert.equal(client.isOpen(), false)
  assert.equal(env.clock.pending().length, 0)
  assert.deepEqual(closes, [])

  env.setHidden(false)
  assert.equal(env.sockets.length, 2)
  env.sockets[1].emitOpen()
  assert.deepEqual(opens, [false, true])

  env.sockets[1].emitClose(1006)
  assert.equal(env.clock.pending().length, 1)
  env.setHidden(true)
  env.clock.advance(60_000)
  assert.equal(env.clock.pending().length, 0)
  const countWhilePaused = env.sockets.length
  env.clock.advance(120_000)
  assert.equal(env.sockets.length, countWhilePaused)
  env.setHidden(false)
  assert.equal(env.sockets.length, countWhilePaused + 1)

  client.close()
})

test("stale socket events after replacement or close are completely ignored", () => {
  const env = createFakeEnvironment()
  const events = []
  const client = connectWebSocket("/ws/feed", {
    ...env.baseOptions,
    staleAfterMs: 10_000,
    onOpen(isReconnect) {
      events.push(["open", isReconnect])
    },
    onMessage(event) {
      events.push(["message", event.data])
    },
    onError() {
      events.push(["error"])
    },
    onClose(event) {
      events.push(["close", event.code])
    },
    onUnavailable(event) {
      events.push(["unavailable", event.code])
    },
  })

  const first = env.sockets[0]
  first.emitOpen()
  env.clock.advance(10_000)
  env.setHidden(true)
  env.setHidden(false)
  assert.equal(env.sockets.length, 2)

  first.emitMessage("late-from-first")
  first.emitError()
  first.emitClose(1008)
  first.emitOpen()
  assert.deepEqual(events, [["open", false]])
  assert.equal(env.sockets.length, 2)

  const second = env.sockets[1]
  second.emitOpen()
  second.emitMessage("fresh")
  assert.deepEqual(events, [
    ["open", false],
    ["open", true],
    ["message", "fresh"],
  ])

  client.close()
  second.emitMessage("after-close")
  second.emitError()
  second.emitClose(1006)
  assert.deepEqual(events, [
    ["open", false],
    ["open", true],
    ["message", "fresh"],
  ])
  assert.equal(env.clock.pending().length, 0)
})

test("close() cancels all timers, removes all listeners, closes socket, and handles close inside onClose", () => {
  const env = createFakeEnvironment()
  const client = connectWebSocket("/ws/feed", {
    ...env.baseOptions,
    pauseWhenHiddenMs: 5_000,
  })
  assert.equal(env.doc.listenerCount("visibilitychange"), 1)
  assert.equal(env.win.listenerCount("online"), 1)

  env.sockets[0].emitOpen()
  env.setHidden(true)
  assert.equal(env.clock.pending().length, 1)

  client.close()
  client.close()
  assert.equal(env.sockets[0].closeCalls.length, 1)
  assert.equal(env.clock.pending().length, 0)
  assert.equal(env.doc.listenerCount(), 0)
  assert.equal(env.win.listenerCount(), 0)
  assert.equal(client.isOpen(), false)

  const env2 = createFakeEnvironment()
  let handle
  handle = connectWebSocket("/ws/once", {
    ...env2.baseOptions,
    onClose() {
      handle.close()
    },
  })
  env2.sockets[0].emitClose(1006)
  assert.equal(env2.clock.pending().length, 0)
  assert.equal(env2.doc.listenerCount(), 0)
  assert.equal(env2.win.listenerCount(), 0)
})

test("send serializes objects as JSON, passes strings and binary through, and returns false when closed", () => {
  const env = createFakeEnvironment()
  const client = connectWebSocket("/ws/game", env.baseOptions)

  assert.equal(client.isOpen(), false)
  assert.equal(client.send("before-open"), false)
  assert.equal(client.send({ move: 1 }), false)

  env.sockets[0].emitOpen()
  assert.equal(client.isOpen(), true)
  assert.equal(client.send("ping"), true)
  assert.equal(client.send({ type: "move", x: 3 }), true)
  const bytes = new Uint8Array([1, 2, 3])
  assert.equal(client.send(bytes), true)

  assert.deepEqual(env.sockets[0].sent, ["ping", '{"type":"move","x":3}', bytes])

  client.close()
  assert.equal(client.isOpen(), false)
  assert.equal(client.send("after-close"), false)
})

test("connectTurboStream connects and disconnects Turbo stream sources across reconnects, stale replacement, pause, and close", () => {
  const env = createFakeEnvironment()
  const turbo = createFakeTurbo()
  const stream = connectTurboStream("/ws/resources", {
    ...env.baseOptions,
    turbo,
    jitter: 0,
    staleAfterMs: 30_000,
    pauseWhenHiddenMs: 60_000,
  })

  assert.equal(env.sockets.length, 1)
  assert.deepEqual([...turbo.active], [env.sockets[0]])

  env.sockets[0].emitOpen()
  env.sockets[0].emitClose(1001)
  assert.equal(turbo.active.size, 0)

  env.clock.advance(1000)
  assert.equal(env.sockets.length, 2)
  assert.deepEqual([...turbo.active], [env.sockets[1]])

  env.sockets[1].emitOpen()
  env.clock.advance(30_000)
  env.setHidden(true)
  env.setHidden(false)
  assert.equal(env.sockets.length, 3)
  assert.deepEqual([...turbo.active], [env.sockets[2]])

  env.sockets[2].emitOpen()
  env.setHidden(true)
  env.clock.advance(60_000)
  assert.equal(turbo.active.size, 0)

  env.setHidden(false)
  assert.equal(env.sockets.length, 4)
  assert.deepEqual([...turbo.active], [env.sockets[3]])

  stream.close()
  assert.equal(turbo.active.size, 0)
  assert.equal(env.doc.listenerCount(), 0)
  assert.equal(env.win.listenerCount(), 0)
})

test("connectTurboStream attaches lazily if globalThis.Turbo loads after socket construction", () => {
  const env = createFakeEnvironment()
  const prevTurbo = globalThis.Turbo
  delete globalThis.Turbo
  try {
    const stream = connectTurboStream("/ws/resources", env.baseOptions)
    const turbo = createFakeTurbo()
    globalThis.Turbo = turbo

    env.sockets[0].emitOpen()
    assert.deepEqual([...turbo.active], [env.sockets[0]])

    stream.close()
    assert.equal(turbo.active.size, 0)
  } finally {
    if (prevTurbo === undefined) delete globalThis.Turbo
    else globalThis.Turbo = prevTurbo
  }
})

test("gantry-turbo-stream-source element manages lifecycle across Turbo Drive navigations and attribute changes", async () => {
  const env = createFakeEnvironment()
  const turbo = createFakeTurbo()

  class FakeHTMLElement extends FakeEventTarget {
    constructor() {
      super()
      this.attrs = new Map()
      this.isConnected = false
      this.dispatched = []
    }
    getAttribute(name) {
      return this.attrs.has(name) ? this.attrs.get(name) : null
    }
    hasAttribute(name) {
      return this.attrs.has(name)
    }
    setAttribute(name, value) {
      const oldVal = this.getAttribute(name)
      const nextVal = String(value)
      this.attrs.set(name, nextVal)
      if (this.constructor.observedAttributes?.includes(name) && typeof this.attributeChangedCallback === "function") {
        this.attributeChangedCallback(name, oldVal, nextVal)
      }
    }
    removeAttribute(name) {
      const oldVal = this.getAttribute(name)
      this.attrs.delete(name)
      if (this.constructor.observedAttributes?.includes(name) && typeof this.attributeChangedCallback === "function") {
        this.attributeChangedCallback(name, oldVal, null)
      }
    }
    dispatchEvent(event) {
      this.dispatched.push(event)
      return super.dispatchEvent(event)
    }
  }

  const ElementClass = defineTurboStreamSourceElement({
    HTMLElement: FakeHTMLElement,
    defaults: { ...env.baseOptions, turbo, jitter: 0 },
  })

  const el = new ElementClass()
  el.isConnected = true
  el.connectedCallback()
  assert.equal(env.sockets.length, 0)

  el.setAttribute("src", "/ws/resources")
  el.setAttribute("terminal-codes", "1008, 4403")
  el.setAttribute("pause-when-hidden-ms", "15000")
  el.setAttribute("stale-after-ms", "45000")

  await Promise.resolve()
  assert.equal(env.sockets.length, 1)
  assert.equal(turbo.active.size, 1)
  assert.equal(env.doc.listenerCount("visibilitychange"), 1)
  assert.equal(env.win.listenerCount("online"), 1)

  const current = env.sockets.at(-1)
  el.connectedCallback()
  assert.equal(env.sockets.at(-1), current)
  assert.equal(turbo.active.size, 1)

  el.connectedMoveCallback()
  assert.equal(env.sockets.at(-1), current)
  assert.equal(turbo.active.size, 1)

  current.emitOpen()
  assert.ok(el.dispatched.some((e) => e.type === "gantry:ws:open" && e.detail.isReconnect === false))

  el.isConnected = false
  el.disconnectedCallback()
  assert.equal(turbo.active.size, 0)
  assert.equal(env.doc.listenerCount(), 0)
  assert.equal(env.win.listenerCount(), 0)
  assert.equal(env.clock.pending().length, 0)

  el.isConnected = true
  el.connectedCallback()
  assert.equal(turbo.active.size, 1)
  const reconnected = env.sockets.at(-1)
  reconnected.emitClose(4403, "forbidden")
  assert.equal(turbo.active.size, 0)
  assert.equal(env.clock.pending().length, 0)
  assert.ok(el.dispatched.some((e) => e.type === "gantry:ws:unavailable" && e.detail.code === 4403))

  el.isConnected = false
  el.disconnectedCallback()

  const el2 = new ElementClass()
  el2.attrs.set("src", "/ws/public")
  el2.attrs.set("terminal-codes", "")
  el2.isConnected = true
  el2.connectedCallback()
  env.sockets.at(-1).emitClose(1008)
  assert.equal(env.clock.pending().length, 1)
  el2.isConnected = false
  el2.disconnectedCallback()
  assert.equal(env.clock.pending().length, 0)
  assert.equal(env.doc.listenerCount(), 0)
  assert.equal(env.win.listenerCount(), 0)
})

test("stale CONNECTING recovery, staleAfterMs=0, initial hidden pause, and reconnect()", () => {
  const env = createFakeEnvironment()
  const client = connectWebSocket("/ws/feed", {
    ...env.baseOptions,
    jitter: 0,
    staleAfterMs: 10_000,
  })
  env.clock.advance(5_000)
  env.setHidden(true)
  env.setHidden(false)
  assert.equal(env.sockets.length, 1)

  env.clock.advance(5_000)
  env.setHidden(true)
  env.setHidden(false)
  assert.equal(env.sockets.length, 2)
  assert.equal(env.sockets[0].closeCalls.length, 1)

  env.sockets[1].emitOpen()
  client.reconnect()
  assert.equal(env.sockets.length, 3)
  assert.equal(env.sockets[1].closeCalls.length, 1)

  client.close()
  client.reconnect()
  assert.equal(env.sockets.length, 3)

  const noStaleEnv = createFakeEnvironment()
  const noStale = connectWebSocket("/ws/feed", {
    ...noStaleEnv.baseOptions,
    staleAfterMs: 0,
  })
  noStaleEnv.sockets[0].emitOpen()
  noStaleEnv.clock.advance(600_000)
  noStaleEnv.setHidden(true)
  noStaleEnv.setHidden(false)
  noStaleEnv.emitOnline()
  assert.equal(noStaleEnv.sockets.length, 1)
  noStale.close()

  const hiddenEnv = createFakeEnvironment({ hidden: true })
  const hiddenClient = connectWebSocket("/ws/room", {
    ...hiddenEnv.baseOptions,
    pauseWhenHiddenMs: 5_000,
  })
  hiddenEnv.sockets[0].emitOpen()
  hiddenEnv.clock.advance(5_000)
  assert.equal(hiddenEnv.sockets[0].closeCalls.length, 1)
  hiddenEnv.setHidden(false)
  assert.equal(hiddenEnv.sockets.length, 2)
  hiddenClient.close()
})

test("gantry-turbo-stream-source reflects src property and honors backoff and pause attributes", async () => {
  const env = createFakeEnvironment()
  const turbo = createFakeTurbo()

  class FakeHTMLElement extends FakeEventTarget {
    constructor() {
      super()
      this.attrs = new Map()
      this.isConnected = false
    }
    getAttribute(name) {
      return this.attrs.has(name) ? this.attrs.get(name) : null
    }
    setAttribute(name, value) {
      const oldVal = this.getAttribute(name)
      const nextVal = String(value)
      this.attrs.set(name, nextVal)
      if (this.constructor.observedAttributes?.includes(name)) {
        this.attributeChangedCallback(name, oldVal, nextVal)
      }
    }
    removeAttribute(name) {
      const oldVal = this.getAttribute(name)
      this.attrs.delete(name)
      if (this.constructor.observedAttributes?.includes(name)) {
        this.attributeChangedCallback(name, oldVal, null)
      }
    }
  }

  const ElementClass = defineTurboStreamSourceElement({
    HTMLElement: FakeHTMLElement,
    defaults: { ...env.baseOptions, turbo },
  })

  const el = new ElementClass()
  el.attrs.set("src", "/ws/one")
  el.attrs.set("initial-delay-ms", "500")
  el.attrs.set("max-delay-ms", "1500")
  el.attrs.set("jitter", "0")
  el.attrs.set("pause-when-hidden-ms", "4000")
  el.isConnected = true
  el.connectedCallback()

  assert.equal(el.src, "/ws/one")
  assert.equal(env.sockets[0].url, "wss://app.example.com/ws/one")

  env.sockets[0].emitClose(1006)
  assert.equal(env.clock.pending()[0].delay, 500)
  env.clock.advance(500)
  env.sockets[1].emitClose(1006)
  assert.equal(env.clock.pending()[0].delay, 1000)
  env.clock.advance(1000)
  env.sockets[2].emitClose(1006)
  assert.equal(env.clock.pending()[0].delay, 1500)
  env.clock.advance(1500)

  env.sockets[3].emitOpen()
  env.setHidden(true)
  env.clock.advance(4000)
  assert.equal(env.sockets[3].closeCalls.length, 1)
  assert.equal(turbo.active.size, 0)
  env.setHidden(false)
  assert.equal(env.sockets.length, 5)
  assert.equal(turbo.active.size, 1)

  el.src = "/ws/two"
  await Promise.resolve()
  assert.equal(env.sockets.at(-1).url, "wss://app.example.com/ws/two")
  assert.equal(turbo.active.size, 1)

  el.src = ""
  await Promise.resolve()
  assert.equal(turbo.active.size, 0)
  assert.equal(env.doc.listenerCount(), 0)
  assert.equal(env.win.listenerCount(), 0)
})

test("default setTimeout and clearTimeout keep globalThis receiver to avoid Illegal invocation in browsers", () => {
  const env = createFakeEnvironment()
  const origSet = globalThis.setTimeout
  const origClear = globalThis.clearTimeout
  let scheduled = 0
  let cleared = 0
  globalThis.setTimeout = function (fn, ms) {
    assert.equal(this, globalThis)
    scheduled += 1
    return env.clock.setTimeout(fn, ms)
  }
  globalThis.clearTimeout = function (id) {
    assert.equal(this, globalThis)
    cleared += 1
    return env.clock.clearTimeout(id)
  }
  try {
    const client = connectWebSocket("/ws/receiver", {
      WebSocket: env.FakeWebSocket,
      window: env.win,
      document: env.doc,
      location: env.location,
      now: env.clock.now,
      random: () => 1,
    })
    env.sockets[0].emitClose(1006)
    assert.equal(scheduled, 1)
    client.close()
    assert.equal(cleared, 1)
  } finally {
    globalThis.setTimeout = origSet
    globalThis.clearTimeout = origClear
  }
})

function createFakeHTMLElementClass() {
  return class FakeHTMLElement extends FakeEventTarget {
    constructor() {
      super()
      this.attrs = new Map()
      this.isConnected = false
      this.dispatched = []
    }
    getAttribute(name) {
      return this.attrs.has(name) ? this.attrs.get(name) : null
    }
    hasAttribute(name) {
      return this.attrs.has(name)
    }
    setAttribute(name, value) {
      const oldVal = this.getAttribute(name)
      const nextVal = String(value)
      this.attrs.set(name, nextVal)
      if (this.constructor.observedAttributes?.includes(name) && typeof this.attributeChangedCallback === "function") {
        this.attributeChangedCallback(name, oldVal, nextVal)
      }
    }
    removeAttribute(name) {
      const oldVal = this.getAttribute(name)
      this.attrs.delete(name)
      if (this.constructor.observedAttributes?.includes(name) && typeof this.attributeChangedCallback === "function") {
        this.attributeChangedCallback(name, oldVal, null)
      }
    }
    dispatchEvent(event) {
      this.dispatched.push(event)
      return super.dispatchEvent(event)
    }
  }
}

test("gantry-turbo-stream-source opens one socket on browser upgrade with multiple observed attributes", () => {
  const env = createFakeEnvironment()
  const turbo = createFakeTurbo()
  const ElementClass = defineTurboStreamSourceElement({
    HTMLElement: createFakeHTMLElementClass(),
    defaults: { ...env.baseOptions, turbo, jitter: 0 },
  })

  const el = new ElementClass()
  el.isConnected = true
  const initialAttrs = [
    ["src", "/ws/resources"],
    ["terminal-codes", "1008,4403"],
    ["pause-when-hidden-ms", "15000"],
    ["stale-after-ms", "45000"],
  ]
  for (const [name, value] of initialAttrs) {
    el.attrs.set(name, value)
  }
  for (const [name, value] of initialAttrs) {
    el.attributeChangedCallback(name, null, value)
  }

  assert.equal(env.sockets.length, 0)

  el.connectedCallback()
  assert.equal(env.sockets.length, 1)
  assert.equal(env.sockets[0].url, "wss://app.example.com/ws/resources")
  assert.equal(turbo.active.size, 1)

  env.sockets[0].emitClose(4403, "forbidden")
  assert.equal(env.clock.pending().length, 0)
  assert.ok(el.dispatched.some((e) => e.type === "gantry:ws:unavailable" && e.detail.code === 4403))

  el.isConnected = false
  el.disconnectedCallback()
})

test("gantry-turbo-stream-source coalesces multiple runtime attribute mutations into one reconnect", async () => {
  const env = createFakeEnvironment()
  const turbo = createFakeTurbo()
  const ElementClass = defineTurboStreamSourceElement({
    HTMLElement: createFakeHTMLElementClass(),
    defaults: { ...env.baseOptions, turbo, jitter: 0 },
  })

  const el = new ElementClass()
  el.attrs.set("src", "/ws/one")
  el.isConnected = true
  el.connectedCallback()
  assert.equal(env.sockets.length, 1)

  el.setAttribute("src", "/ws/two")
  el.setAttribute("terminal-codes", "1008,4404")
  el.setAttribute("initial-delay-ms", "250")
  el.setAttribute("stale-after-ms", "30000")

  await Promise.resolve()
  assert.equal(env.sockets.length, 2)
  assert.equal(env.sockets[0].closeCalls.length, 1)
  assert.equal(env.sockets[1].url, "wss://app.example.com/ws/two")
  assert.equal(turbo.active.size, 1)

  env.sockets[1].emitClose(1006)
  assert.equal(env.clock.pending()[0].delay, 250)
  env.clock.advance(250)
  assert.equal(env.sockets.length, 3)

  env.sockets[2].emitClose(4404, "gone")
  assert.equal(env.clock.pending().length, 0)

  el.setAttribute("src", "/ws/three")
  el.isConnected = false
  el.disconnectedCallback()
  await Promise.resolve()
  assert.equal(env.sockets.length, 3)
  assert.equal(turbo.active.size, 0)
})

test("onClose calling reconnect() is not clobbered by a retry timer, and throwing in onClose still reconnects", () => {
  const env1 = createFakeEnvironment()
  let client1
  client1 = connectWebSocket("/ws/reconnect-in-close", {
    ...env1.baseOptions,
    jitter: 0,
    onClose(_event, { terminal }) {
      if (!terminal) {
        client1.reconnect()
      }
    },
  })

  env1.sockets[0].emitOpen()
  env1.sockets[0].emitClose(1006)
  assert.equal(env1.sockets.length, 2)
  assert.equal(env1.clock.pending().length, 0)

  env1.clock.advance(10_000)
  assert.equal(env1.sockets.length, 2)
  assert.equal(env1.sockets[1].closeCalls.length, 0)
  client1.close()

  const env2 = createFakeEnvironment()
  const client2 = connectWebSocket("/ws/throw-in-close", {
    ...env2.baseOptions,
    jitter: 0,
    onClose() {
      throw new Error("boom")
    },
  })

  env2.sockets[0].emitOpen()
  assert.throws(() => env2.sockets[0].emitClose(1006), /boom/)
  assert.equal(env2.clock.pending().length, 1)
  assert.equal(env2.clock.pending()[0].delay, 1000)

  env2.clock.advance(1000)
  assert.equal(env2.sockets.length, 2)
  client2.close()
})

test("close() falls back to bare ws.close() when close code or UTF-8 reason is rejected by WebSocket", () => {
  const invalidCases = [
    ["invalid code 1001", [1001]],
    ["ASCII reason > 123 bytes", [1000, "x".repeat(124)]],
    ["UTF-8 multi-byte reason > 123 bytes", [1000, "é".repeat(62)]],
  ]

  for (const [label, args] of invalidCases) {
    const env = createFakeEnvironment()
    const client = connectWebSocket("/ws/close-fallback", env.baseOptions)
    env.sockets[0].emitOpen()
    client.close(...args)
    assert.equal(env.sockets[0].readyState, env.FakeWebSocket.CLOSED, label)
    assert.equal(env.sockets[0].closeCalls.length, 1, label)
  }

  const validEnv = createFakeEnvironment()
  const validClient = connectWebSocket("/ws/close-valid", validEnv.baseOptions)
  validEnv.sockets[0].emitOpen()
  validClient.close(4000, "done")
  assert.equal(validEnv.sockets[0].readyState, validEnv.FakeWebSocket.CLOSED)
  assert.deepEqual(validEnv.sockets[0].closeCalls, [{ code: 4000, reason: "done" }])
})

test("connectTurboStream attaches when globalThis.Turbo appears after open and delivers the first message", () => {
  const env = createFakeEnvironment()
  const prevTurbo = globalThis.Turbo
  delete globalThis.Turbo
  try {
    const stream = connectTurboStream("/ws/late-turbo", env.baseOptions)
    env.sockets[0].emitOpen()

    const turbo = createFakeTurbo()
    globalThis.Turbo = turbo

    const first = '<turbo-stream action="append" target="list"><template>1</template></turbo-stream>'
    const second = '<turbo-stream action="append" target="list"><template>2</template></turbo-stream>'
    env.sockets[0].emitMessage(first)
    assert.deepEqual([...turbo.active], [env.sockets[0]])
    assert.deepEqual(turbo.directRendered, [first])
    assert.deepEqual(turbo.rendered, [first])

    env.sockets[0].emitMessage(second)
    assert.deepEqual(turbo.directRendered, [first])
    assert.deepEqual(turbo.streamSourceMessages, [second])
    assert.deepEqual(turbo.rendered, [first, second])

    stream.close()
    assert.equal(turbo.active.size, 0)

    delete globalThis.Turbo
    const binEnv = createFakeEnvironment()
    const binStream = connectTurboStream("/ws/late-turbo-binary", binEnv.baseOptions)
    binEnv.sockets[0].emitOpen()
    const binTurbo = createFakeTurbo()
    globalThis.Turbo = binTurbo
    binEnv.sockets[0].emitMessage(new Uint8Array([1, 2, 3]))
    assert.deepEqual([...binTurbo.active], [binEnv.sockets[0]])
    assert.deepEqual(binTurbo.directRendered, [])
    binEnv.sockets[0].emitMessage(first)
    assert.deepEqual(binTurbo.streamSourceMessages, [first])
    binStream.close()
  } finally {
    if (prevTurbo === undefined) delete globalThis.Turbo
    else globalThis.Turbo = prevTurbo
  }
})

test("connectWebSocket reports constructor errors via onError, stops on permanent errors, and retries transient errors", () => {
  for (const name of ["SyntaxError", "SecurityError"]) {
    const env = createFakeEnvironment()
    let calls = 0
    class PermanentFailWS {
      constructor() {
        calls += 1
        throw new DOMException(`${name} from constructor`, name)
      }
    }
    const errors = []
    const closes = []
    const unavailable = []
    connectWebSocket("/ws/bad", {
      ...env.baseOptions,
      WebSocket: PermanentFailWS,
      jitter: 0,
      onError(err) {
        errors.push(err)
      },
      onClose(event, info) {
        closes.push({ event, info })
      },
      onUnavailable(event) {
        unavailable.push(event)
      },
    })

    assert.equal(calls, 1)
    assert.equal(errors.length, 1)
    assert.equal(errors[0].name, name)
    assert.equal(closes.length, 1)
    assert.equal(closes[0].info.terminal, true)
    assert.equal(closes[0].info.code, 0)
    assert.equal(unavailable.length, 1)
    assert.equal(env.clock.pending().length, 0)
    assert.equal(env.doc.listenerCount(), 0)
    assert.equal(env.win.listenerCount(), 0)

    env.clock.advance(60_000)
    env.emitOnline()
    env.setHidden(true)
    env.setHidden(false)
    assert.equal(calls, 1)
  }

  const transientEnv = createFakeEnvironment()
  let attempts = 0
  class TransientFailWS {
    constructor(url) {
      attempts += 1
      if (attempts === 1) {
        throw new Error("temporary failure")
      }
      return new transientEnv.FakeWebSocket(url)
    }
  }
  const errors = []
  const closes = []
  const client = connectWebSocket("/ws/flaky", {
    ...transientEnv.baseOptions,
    WebSocket: TransientFailWS,
    jitter: 0,
    onError(err) {
      errors.push(err)
    },
    onClose(event, info) {
      closes.push({ event, info })
    },
  })

  assert.equal(attempts, 1)
  assert.equal(errors.length, 1)
  assert.equal(errors[0].message, "temporary failure")
  assert.equal(closes.length, 0)
  assert.equal(transientEnv.clock.pending().length, 1)
  assert.equal(transientEnv.clock.pending()[0].delay, 1000)

  transientEnv.clock.advance(1000)
  assert.equal(attempts, 2)
  assert.equal(transientEnv.sockets.length, 1)
  client.close()
})

test("gantry-turbo-stream-source keeps default terminal code 1008 when terminal-codes is malformed", () => {
  for (const malformed of ["1008;4403", "not-a-code", ",,,"]) {
    const env = createFakeEnvironment()
    const turbo = createFakeTurbo()
    const ElementClass = defineTurboStreamSourceElement({
      HTMLElement: createFakeHTMLElementClass(),
      defaults: { ...env.baseOptions, turbo, jitter: 0 },
    })

    const el = new ElementClass()
    el.attrs.set("src", "/ws/secure")
    el.attrs.set("terminal-codes", malformed)
    el.isConnected = true
    el.connectedCallback()

    env.sockets[0].emitClose(1008, "policy violation")
    assert.equal(env.clock.pending().length, 0, malformed)
    assert.ok(
      el.dispatched.some((e) => e.type === "gantry:ws:unavailable" && e.detail.code === 1008),
      malformed,
    )

    el.isConnected = false
    el.disconnectedCallback()
  }
})

test("gantry-turbo-stream-source reconnects after removal on synchronous SyntaxError and later reinsertion", () => {
  const env = createFakeEnvironment()
  const turbo = createFakeTurbo()

  class ConditionalFailWS {
    constructor(url) {
      if (url.includes("/bad")) {
        throw new DOMException("Invalid WebSocket URL", "SyntaxError")
      }
      return new env.FakeWebSocket(url)
    }
  }

  const ElementClass = defineTurboStreamSourceElement({
    HTMLElement: createFakeHTMLElementClass(),
    defaults: { ...env.baseOptions, WebSocket: ConditionalFailWS, turbo, jitter: 0 },
  })

  const el = new ElementClass()
  el.attrs.set("src", "/ws/bad")
  el.addEventListener("gantry:ws:close", (event) => {
    if (!event.detail.terminal) return
    el.isConnected = false
    el.disconnectedCallback()
  })

  el.isConnected = true
  el.connectedCallback()

  assert.equal(env.sockets.length, 0)
  assert.equal(turbo.active.size, 0)
  assert.equal(env.doc.listenerCount(), 0)
  assert.equal(env.win.listenerCount(), 0)

  el.setAttribute("src", "/ws/good")
  el.isConnected = true
  el.connectedCallback()

  assert.equal(env.sockets.length, 1)
  assert.equal(env.sockets[0].url, "wss://app.example.com/ws/good")
  assert.equal(turbo.active.size, 1)
  assert.equal(env.doc.listenerCount("visibilitychange"), 1)
  assert.equal(env.win.listenerCount("online"), 1)
  assert.equal(el.dispatched.filter((e) => e.type === "gantry:ws:unavailable").length, 0)

  el.isConnected = false
  el.disconnectedCallback()
  assert.equal(env.sockets[0].readyState, env.FakeWebSocket.CLOSED)
  assert.equal(turbo.active.size, 0)
  assert.equal(env.doc.listenerCount(), 0)
  assert.equal(env.win.listenerCount(), 0)
})

test("gantry-turbo-stream-source closes inner socket when gantry:ws:close removes, fixes src, and reinserts synchronously", () => {
  const env = createFakeEnvironment()
  const turbo = createFakeTurbo()

  class ConditionalFailWS {
    constructor(url) {
      if (url.includes("/bad")) {
        throw new DOMException("Invalid WebSocket URL", "SyntaxError")
      }
      return new env.FakeWebSocket(url)
    }
  }

  const ElementClass = defineTurboStreamSourceElement({
    HTMLElement: createFakeHTMLElementClass(),
    defaults: { ...env.baseOptions, WebSocket: ConditionalFailWS, turbo, jitter: 0 },
  })

  const el = new ElementClass()
  el.attrs.set("src", "/ws/bad")
  el.addEventListener("gantry:ws:close", (event) => {
    if (!event.detail.terminal) return
    el.isConnected = false
    el.disconnectedCallback()
    el.setAttribute("src", "/ws/good")
    el.isConnected = true
    el.connectedCallback()
  })

  el.isConnected = true
  el.connectedCallback()

  assert.equal(env.sockets.length, 1)
  assert.equal(env.sockets[0].url, "wss://app.example.com/ws/good")
  assert.equal(turbo.active.size, 1)
  assert.equal(env.doc.listenerCount("visibilitychange"), 1)
  assert.equal(env.win.listenerCount("online"), 1)

  env.sockets[0].emitOpen()
  assert.equal(el.dispatched.filter((e) => e.type === "gantry:ws:open").length, 1)

  el.isConnected = false
  el.disconnectedCallback()

  const openSockets = env.sockets.filter((s) => s.readyState !== env.FakeWebSocket.CLOSED)
  assert.equal(openSockets.length, 0)
  assert.equal(turbo.active.size, 0)
  assert.equal(env.doc.listenerCount(), 0)
  assert.equal(env.win.listenerCount(), 0)
  assert.equal(env.clock.pending().length, 0)
  assert.equal(el.dispatched.filter((e) => e.type === "gantry:ws:unavailable").length, 0)
})

test("gantry-turbo-stream-source cleans up timers and listeners if defaults.onError removes element synchronously", () => {
  const env = createFakeEnvironment()
  const turbo = createFakeTurbo()
  let fail = true

  class TransientFailWS {
    constructor(url) {
      if (fail) {
        throw new Error("transient failure")
      }
      return new env.FakeWebSocket(url)
    }
  }

  let el
  const ElementClass = defineTurboStreamSourceElement({
    HTMLElement: createFakeHTMLElementClass(),
    defaults: {
      ...env.baseOptions,
      WebSocket: TransientFailWS,
      turbo,
      jitter: 0,
      onError() {
        el.isConnected = false
        el.disconnectedCallback()
      },
    },
  })

  el = new ElementClass()
  el.attrs.set("src", "/ws/flaky")
  el.isConnected = true
  el.connectedCallback()

  assert.equal(env.clock.pending().length, 0)
  assert.equal(env.doc.listenerCount(), 0)
  assert.equal(env.win.listenerCount(), 0)

  fail = false
  el.isConnected = true
  el.connectedCallback()
  assert.equal(env.sockets.length, 1)

  el.isConnected = false
  el.disconnectedCallback()
  assert.equal(env.sockets[0].readyState, env.FakeWebSocket.CLOSED)
  assert.equal(env.doc.listenerCount(), 0)
  assert.equal(env.win.listenerCount(), 0)
})

test("connectTurboStream skips onMessage when late Turbo renderStreamMessage closes the stream", () => {
  const env = createFakeEnvironment()
  const prevTurbo = globalThis.Turbo
  delete globalThis.Turbo
  try {
    const messages = []
    let stream
    stream = connectTurboStream("/ws/late-remove", {
      ...env.baseOptions,
      onMessage(event) {
        messages.push(event.data)
      },
    })
    env.sockets[0].emitOpen()

    const turbo = createFakeTurbo()
    const origRender = turbo.renderStreamMessage
    turbo.renderStreamMessage = (data) => {
      origRender(data)
      stream.close()
    }
    globalThis.Turbo = turbo

    env.sockets[0].emitMessage('<turbo-stream action="remove" target="source"></turbo-stream>')
    assert.deepEqual(messages, [])
    assert.equal(turbo.active.size, 0)
    assert.equal(env.doc.listenerCount(), 0)
    assert.equal(env.win.listenerCount(), 0)
  } finally {
    if (prevTurbo === undefined) delete globalThis.Turbo
    else globalThis.Turbo = prevTurbo
  }
})

test("connectTurboStream updates state before disconnectStreamSource so re-entrant reconnect() is not clobbered", () => {
  const env = createFakeEnvironment()
  const turbo = createFakeTurbo()
  let stream
  const origDisconnect = turbo.disconnectStreamSource
  let reconnectedOnce = false
  turbo.disconnectStreamSource = (source) => {
    origDisconnect(source)
    if (!reconnectedOnce) {
      reconnectedOnce = true
      stream.reconnect()
    }
  }
  stream = connectTurboStream("/ws/detach-reenter", {
    ...env.baseOptions,
    turbo,
    jitter: 0,
  })

  env.sockets[0].emitOpen()
  env.sockets[0].emitClose(1006)
  assert.equal(env.sockets.length, 2)
  assert.equal(env.clock.pending().length, 0)
  env.clock.advance(10_000)
  assert.equal(env.sockets.length, 2)
  assert.equal(env.sockets[1].closeCalls.length, 0)
  stream.close()
})

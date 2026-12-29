const SHIFT_EVERY = 60_000
const REFRESH_EVERY = 60_000

const root = document.documentElement
let wod = document.querySelector("[data-wod]")

function fit() {
  let lo = 8
  let hi = innerHeight / 18
  for (let i = 0; i < 12; i++) {
    const size = (lo + hi) / 2
    root.style.fontSize = `${size}px`
    if (wod.scrollHeight <= wod.clientHeight && wod.scrollWidth <= wod.clientWidth) lo = size
    else hi = size
  }
  root.style.fontSize = `${lo}px`
}

let at = [0, 0]
function shift() {
  let x, y
  do {
    x = Math.random() * 2 - 1
    y = Math.random() * 2 - 1
  } while (Math.hypot(x - at[0], y - at[1]) < 0.5)
  at = [x, y]
  root.style.setProperty("--x", x.toFixed(3))
  root.style.setProperty("--y", y.toFixed(3))
}

async function refresh() {
  let next
  try {
    const response = await fetch(location.href, { cache: "no-store" })
    if (!response.ok) return
    next = new DOMParser().parseFromString(await response.text(), "text/html")
  } catch {
    return
  }
  const head = (doc) => [...doc.head.children].map((el) => el.outerHTML).join("")
  if (head(next) !== head(document)) return location.reload()
  const fresh = next.querySelector("[data-wod]")
  if (fresh && !wod.isEqualNode(fresh)) {
    const adopted = document.importNode(fresh, true)
    wod.replaceWith(adopted)
    wod = adopted
    fit()
  }
}

async function stayAwake() {
  try {
    await navigator.wakeLock?.request("screen")
  } catch {}
}
document.addEventListener("visibilitychange", () => {
  if (document.visibilityState === "visible") stayAwake()
})

fit()
document.fonts.ready.then(fit)
addEventListener("resize", fit)
setInterval(shift, SHIFT_EVERY)
setInterval(refresh, REFRESH_EVERY)
stayAwake()

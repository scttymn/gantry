document.addEventListener("click", (event) => {
  const toggle = event.target.closest("[data-nav-toggle]")
  if (toggle) {
    const menu = document.getElementById(toggle.getAttribute("aria-controls"))
    setMenu(toggle, menu, menu.hidden)
    return
  }
  const item = event.target.closest("[data-nav-menu] a")
  if (item) {
    const menu = item.closest("[data-nav-menu]")
    setMenu(document.querySelector(`[aria-controls="${menu.id}"]`), menu, false)
  }
})

function setMenu(toggle, menu, open) {
  menu.hidden = !open
  toggle.setAttribute("aria-expanded", String(open))
  if (open) menu.style.maxHeight = `${Math.max(innerHeight - menu.getBoundingClientRect().top, 200)}px`
}

const accordionMode = matchMedia("(max-width: 1024px)")
for (const services of document.querySelectorAll("[data-services]")) {
  const cards = [...services.querySelectorAll("[data-service-card]")]
  const panels = [...services.querySelectorAll("[data-service-panel]")]
  const accordion = () => accordionMode.matches
  const show = (index) => {
    cards.forEach((card, i) => card.setAttribute("aria-expanded", String(i === index)))
    panels.forEach((panel, i) => (panel.hidden = i !== index))
  }
  if (cards.length && accordion()) show(-1)
  services.dataset.ready = ""

  services.addEventListener("click", (event) => {
    const card = event.target.closest("[data-service-card]")
    if (!card) return
    const index = cards.indexOf(card)
    if (card.getAttribute("aria-expanded") === "true") {
      if (accordion()) show(-1)
      return
    }
    show(index)
    if (accordion() && card.getBoundingClientRect().top < 80) {
      card.scrollIntoView({ behavior: "smooth", block: "start" })
    }
  })
}

document.addEventListener("click", (event) => {
  for (const menu of document.querySelectorAll("details[data-dropdown][open]")) {
    if (!menu.contains(event.target)) menu.open = false
  }
})
document.addEventListener("keydown", (event) => {
  if (event.key !== "Escape") return
  for (const menu of document.querySelectorAll("details[data-dropdown][open]")) menu.open = false
})

const CHAT_LOADER = "https://widgets.leadconnectorhq.com/loader.js"
const CHAT_RESOURCES = "https://widgets.leadconnectorhq.com/chat-widget/loader.js"

if (document.querySelector("[data-chat-widget]") && !document.querySelector(`script[src="${CHAT_LOADER}"]`)) {
  const load = () => {
    const script = document.createElement("script")
    script.src = CHAT_LOADER
    script.async = true
    script.dataset.resourcesUrl = CHAT_RESOURCES
    document.head.append(script)
  }
  const signs = ["scroll", "pointerdown", "pointermove", "keydown", "touchstart"]
  let started = false
  let timer
  const start = () => {
    if (started) return
    started = true
    clearTimeout(timer)
    signs.forEach((sign) => removeEventListener(sign, start, { capture: true }))
    load()
  }
  signs.forEach((sign) => addEventListener(sign, start, { capture: true, passive: true }))
  const later = () => (timer = setTimeout(start, 6000))
  document.readyState === "complete" ? later() : addEventListener("load", later, { once: true })
}

document.addEventListener("error", (event) => {
  const photo = event.target.closest?.("[data-photo]")
  if (event.target.tagName === "IMG" && photo) photo.classList.add("photo--broken")
}, true)
for (const img of document.querySelectorAll("[data-photo] img:not([loading=lazy])")) {
  if (img.complete && img.naturalWidth === 0) img.closest("[data-photo]").classList.add("photo--broken")
}

for (const carousel of document.querySelectorAll("[data-carousel]")) {
  const track = carousel.querySelector("[data-carousel-track]")
  const prev = carousel.querySelector("[data-carousel-prev]")
  const next = carousel.querySelector("[data-carousel-next]")
  const still = matchMedia("(prefers-reduced-motion: reduce)")
  const page = (direction) => track.scrollBy({ left: direction * track.clientWidth, behavior: still.matches ? "auto" : "smooth" })
  const update = () => {
    prev.disabled = track.scrollLeft <= 1
    next.disabled = track.scrollLeft + track.clientWidth >= track.scrollWidth - 1
  }
  prev.addEventListener("click", () => page(-1))
  next.addEventListener("click", () => page(1))
  track.addEventListener("scroll", update, { passive: true })
  addEventListener("resize", update)
  update()
}

document.addEventListener("click", (event) => {
  const schedule = event.target.closest("[data-schedule]")
  if (!schedule) return

  if (event.target.tagName === "DIALOG") return event.target.close()
  if (event.target.closest("[data-close-dialog]")) return closeDialogs(schedule)

  const tab = event.target.closest("[data-pick-day]")
  if (tab) {
    const day = Number(tab.dataset.pickDay)
    schedule.querySelectorAll("[data-pick-day]").forEach((t, i) => t.setAttribute("aria-selected", String(i === day)))
    schedule.querySelectorAll("[data-day-panel]").forEach((panel, i) => (panel.hidden = i !== day))
    return
  }

  const slot = event.target.closest("[data-class]")
  if (slot) {
    const data = JSON.parse(slot.dataset.class)
    const dialog = schedule.querySelector("[data-class-dialog]")
    for (const key of ["name", "when", "coach", "spots"]) dialog.querySelector(`[data-field="${key}"]`).textContent = data[key]
    dialog.querySelector('[data-field="url"]').href = data.url
    return showDialog(dialog)
  }

  const wod = event.target.closest("[data-open-wod]")
  if (wod) {
    const dialog = schedule.querySelector(`[data-wod-dialog="${wod.dataset.openWod}"]`)
    if (dialog) showDialog(dialog)
  }
})

function showDialog(dialog) {
  dialog.showModal()
  dialog.focus({ preventScroll: true })
}

function closeDialogs(root) {
  root.querySelectorAll("dialog[open]").forEach((dialog) => dialog.close())
}

const GROW_EMBED = "https://api.grow.pushpress.com/js/form_embed.js"
for (const intent of ["pointerover", "focusin", "touchstart"]) {
  document.addEventListener(intent, (event) => {
    const dialog = document.querySelector("[data-start-dialog]")
    if (dialog && event.target.closest?.("[data-open-start]")) loadFrames(dialog)
  }, { passive: true })
}

document.addEventListener("click", (event) => {
  const dialog = document.querySelector("[data-start-dialog]")
  if (!dialog) return
  const trigger = event.target.closest("[data-open-start]")
  if (trigger) {
    event.preventDefault()
    loadFrames(dialog)
    const wanted = trigger.dataset.openStart
    const target = wanted && [...dialog.querySelectorAll("[data-start-step]")].find((s) => s.dataset.startStep === wanted)
    showStartStep(dialog, target ? wanted : dialog.querySelector("[data-start-step]").dataset.startStep)
    return showDialog(dialog)
  }
  if (!dialog.contains(event.target)) return
  if (event.target === dialog || event.target.closest("[data-close-dialog]")) return dialog.close()
  const pick = event.target.closest("[data-start-pick]")
  if (pick) showStartStep(dialog, pick.dataset.startPick)
})

function showStartStep(dialog, key) {
  for (const step of dialog.querySelectorAll("[data-start-step]")) step.hidden = step.dataset.startStep !== key
  dialog.scrollTop = 0
}

function loadFrames(dialog) {
  for (const frame of dialog.querySelectorAll("iframe[data-src]")) {
    if ("loading" in frame.dataset) continue
    frame.dataset.loading = ""
    frame.addEventListener("load", () => frame.classList.add("is-loaded"), { once: true })
    growEmbed().then(() => (frame.src = frame.dataset.src))
  }
}

const formDialog = (link) => document.querySelector(`[data-form-dialog="${link.dataset.openForm}"]`)
for (const intent of ["pointerover", "focusin", "touchstart"]) {
  document.addEventListener(intent, (event) => {
    const link = event.target.closest?.("[data-open-form]")
    const dialog = link && formDialog(link)
    if (dialog) loadFrames(dialog)
  }, { passive: true })
}

document.addEventListener("click", (event) => {
  const link = event.target.closest("[data-open-form]")
  if (link) {
    const dialog = formDialog(link)
    if (!dialog) return
    event.preventDefault()
    loadFrames(dialog)
    return showDialog(dialog)
  }
  const dialog = event.target.closest("[data-form-dialog]")
  if (dialog && (event.target === dialog || event.target.closest("[data-close-dialog]"))) dialog.close()
})

let growEmbedLoading
function growEmbed() {
  growEmbedLoading ??= new Promise((resolve) => {
    const script = document.createElement("script")
    script.src = GROW_EMBED
    script.async = true
    script.onload = script.onerror = resolve
    document.head.append(script)
  })
  return growEmbedLoading
}
document.addEventListener("click", (event) => {
  const use = event.target.closest("[data-theme-suggestion]")
  if (use) window.parent.postMessage({ themeSuggestion: { part: use.dataset.part, color: use.dataset.color } }, window.location.origin)
})

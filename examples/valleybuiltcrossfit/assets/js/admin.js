document.addEventListener("submit", (event) => {
  const asking = event.submitter?.dataset.confirm || event.target.dataset.confirm
  if (asking && !confirm(asking)) event.preventDefault()
})

for (const editor of document.querySelectorAll("[data-theme-editor]")) {
  const frame = editor.querySelector("[data-theme-frame]")
  const hex = (part) => editor.querySelector(`[data-theme-hex="${part}"]`)
  const swatch = (part) => editor.querySelector(`[data-theme-swatch="${part}"]`)
  let timer
  const refresh = () => {
    clearTimeout(timer)
    timer = setTimeout(() => {
      const fields = [...editor.querySelectorAll("[data-theme-hex]")].map((f) => [f.dataset.themeHex, f.value])
        .concat([...editor.querySelectorAll("[data-theme-setting]")].map((f) => [f.dataset.themeSetting, f.value]))
      frame.src = `${editor.dataset.previewUrl}?${new URLSearchParams(fields)}`
    }, 150)
  }
  editor.addEventListener("input", (event) => {
    const picked = event.target.dataset.themeSwatch
    if (picked) {
      hex(picked).value = event.target.value
      return refresh()
    }
    const typed = event.target.dataset.themeHex
    if (typed) {
      const value = event.target.value.trim()
      const color = value.startsWith("#") ? value : `#${value}`
      if (/^#[0-9a-f]{6}$/i.test(color)) swatch(typed).value = color.toLowerCase()
      refresh()
    }
  })
  editor.addEventListener("change", (event) => {
    if (event.target.dataset.themeSetting) refresh()
  })
  window.addEventListener("message", (event) => {
    if (event.origin !== window.location.origin || !event.data?.themeSuggestion) return
    const { part, color } = event.data.themeSuggestion
    if (!/^#[0-9a-f]{6}$/.test(color) || !hex(part)) return
    hex(part).value = color
    swatch(part).value = color
    refresh()
  })
}

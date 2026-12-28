/**
 * The browser may keep a page in memory when the person leaves it and show it
 * again, unchanged, on Back. After a sign-out that is the signed-in console
 * with its figures. A page that comes back from memory is therefore hidden
 * and loaded again, so its session is checked like that of any other visit.
 */
export function reloadWhenRestored(): void {
  window.addEventListener('pageshow', (event) => {
    if (!event.persisted) return
    document.documentElement.style.visibility = 'hidden'
    window.location.reload()
  })
}

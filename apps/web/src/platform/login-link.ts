// Consume before mounting React: StrictMode must not consume the URL twice.
export function takeLoginAccount(): string | undefined {
  const url = new URL(window.location.href)
  if (!url.searchParams.has('account')) return undefined
  const account = url.searchParams.get('account') ?? ''
  url.searchParams.delete('account')
  window.history.replaceState(window.history.state, '', url.pathname + url.search + url.hash)
  return account || undefined
}

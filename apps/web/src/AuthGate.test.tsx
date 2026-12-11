import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { StrictMode } from 'react'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { AuthGate } from './AuthGate'
import { api, APIError } from './api'
import { initializePlayerSession } from './player-store'
import { notifyAuthExpired } from './platform/auth-events'

vi.mock('./App', () => ({ App: ({ onLogout }: { onLogout: () => void }) => <div>受保护音乐库<button onClick={onLogout}>退出登录</button></div> }))
vi.mock('./player-store', () => ({ initializePlayerSession: vi.fn(() => vi.fn()) }))
vi.mock('./api', () => ({
  APIError: class extends Error { constructor(message: string, readonly status: number) { super(message) } },
  api: { currentUser: vi.fn(), login: vi.fn(), logout: vi.fn(), siteInfo: vi.fn() },
}))
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.resetAllMocks() })
const first = { id: 'first', isDefault: true }
function setup(site: { beianNumber: string } | Error = { beianNumber: '' }, initialAccount?: string, strict = false) {
  vi.mocked(api.siteInfo).mockImplementation(() => (site instanceof Error ? Promise.reject(site) : Promise.resolve(site)))
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  client.setQueryData(['playlists'], ['old private content'])
  const gate = <QueryClientProvider client={client}><AuthGate initialAccount={initialAccount}/></QueryClientProvider>
  render(strict ? <StrictMode>{gate}</StrictMode> : gate)
  return client
}

it('logs into the query account instead of restoring a previous identity and clears old queries', async () => {
  vi.spyOn(window, 'confirm').mockReturnValue(true)
  vi.mocked(api.currentUser).mockResolvedValue(first)
  vi.mocked(api.login).mockResolvedValue({ id: 'guest', isDefault: false })
  vi.mocked(api.logout).mockResolvedValue(undefined)
  const client = setup(undefined, 'guest')
  await screen.findByText('受保护音乐库')
  expect(api.login).toHaveBeenCalledExactlyOnceWith('guest')
  expect(api.currentUser).not.toHaveBeenCalled()
  expect(initializePlayerSession).toHaveBeenLastCalledWith({ id: 'guest', isDefault: false })
  expect(client.getQueryCache().getAll()).toHaveLength(0)
  fireEvent.click(screen.getByRole('button', { name: '退出登录' }))
  await screen.findByRole('textbox', { name: '账号' })
  expect(api.login).toHaveBeenCalledTimes(1)
})

it('does not send duplicate query logins in StrictMode', async () => {
  vi.mocked(api.login).mockResolvedValue({ id: 'guest', isDefault: false })
  setup(undefined, 'guest', true)
  await screen.findByText('受保护音乐库')
  expect(api.login).toHaveBeenCalledExactlyOnceWith('guest')
  expect(initializePlayerSession).toHaveBeenCalledTimes(1)
})

it('keeps an invalid query account editable and never falls back to a previous identity', async () => {
  vi.mocked(api.currentUser).mockResolvedValue(first)
  vi.mocked(api.login).mockImplementation(async () => { notifyAuthExpired(); throw new APIError('账号无效', 401) })
  setup(undefined, 'invalid')
  expect((await screen.findByRole('alert')).textContent).toContain('账号无效')
  expect((screen.getByRole('textbox', { name: '账号' }) as HTMLInputElement).value).toBe('invalid')
  expect(screen.queryByText('受保护音乐库')).toBeNull()
  expect(api.currentUser).not.toHaveBeenCalled()
  expect(initializePlayerSession).not.toHaveBeenCalled()
  vi.mocked(api.login).mockResolvedValue(first)
  fireEvent.change(screen.getByRole('textbox'), { target: { value: 'correct' } })
  fireEvent.click(screen.getByRole('button', { name: '登录' }))
  await screen.findByText('受保护音乐库')
})

it('requires login and uses a visible account field with no registration or password field', async () => {
  vi.mocked(api.currentUser).mockRejectedValue(new APIError('请先登录', 401))
  vi.mocked(api.login).mockRejectedValueOnce(new APIError('账号无效', 401)).mockResolvedValueOnce(first)
  setup()
  const input = await screen.findByRole('textbox', { name: '账号' })
  expect((input as HTMLInputElement).type).toBe('text')
  expect(screen.queryByText('注册')).toBeNull()
  expect(screen.queryByText('受保护音乐库')).toBeNull()
  fireEvent.change(input, { target: { value: 'wrong' } }); fireEvent.click(screen.getByRole('button', { name: '登录' }))
  expect((await screen.findByRole('alert')).textContent).toContain('账号无效')
  fireEvent.change(input, { target: { value: 'provided account' } }); fireEvent.click(screen.getByRole('button', { name: '登录' }))
  await screen.findByText('受保护音乐库')
  expect(api.login).toHaveBeenLastCalledWith('provided account')
  expect(initializePlayerSession).toHaveBeenCalledWith(first)
  expect(screen.queryByRole('textbox')).toBeNull()
})

it('restores identity before playback and clears private queries on logout or a 401', async () => {
  vi.spyOn(window, 'confirm').mockReturnValue(true)
  vi.mocked(api.currentUser).mockResolvedValue(first)
  vi.mocked(api.logout).mockResolvedValue(undefined)
  const client = setup()
  await screen.findByText('受保护音乐库')
  fireEvent.click(screen.getByRole('button', { name: '退出登录' }))
  await screen.findByRole('textbox', { name: '账号' })
  expect(client.getQueryCache().getAll()).toHaveLength(0)
  vi.mocked(api.login).mockResolvedValue({ id: 'second', isDefault: false })
  fireEvent.change(screen.getByRole('textbox'), { target: { value: 'second account' } }); fireEvent.click(screen.getByRole('button', { name: '登录' }))
  await screen.findByText('受保护音乐库')
  expect(initializePlayerSession).toHaveBeenLastCalledWith({ id: 'second', isDefault: false })
  act(() => { notifyAuthExpired() })
  expect(screen.queryByText('受保护音乐库')).toBeNull()
  expect((screen.getByRole('textbox') as HTMLInputElement).value).toBe('')
})

it('keeps the session visible if logout fails and does not interpret network errors as login success', async () => {
  vi.spyOn(window, 'confirm').mockReturnValue(true)
  vi.mocked(api.currentUser).mockRejectedValueOnce(new Error('offline'))
  const client = setup()
  expect((await screen.findByRole('alert')).textContent).toContain('无法连接服务器')
  expect(screen.queryByText('受保护音乐库')).toBeNull()
  vi.mocked(api.login).mockResolvedValue(first)
  fireEvent.change(screen.getByRole('textbox'), { target: { value: 'account' } }); fireEvent.click(screen.getByRole('button', { name: '登录' }))
  await screen.findByText('受保护音乐库')
  vi.mocked(api.logout).mockRejectedValueOnce(new Error('退出失败'))
  fireEvent.click(screen.getByRole('button', { name: '退出登录' }))
  expect((await screen.findByRole('alert')).textContent).toContain('退出失败')
  expect(screen.getByText('受保护音乐库')).toBeTruthy()
  await waitFor(() => expect(client.getQueryCache().getAll()).toHaveLength(1))
})

it('retains the player and private queries when logout confirmation is cancelled', async () => {
  vi.mocked(api.currentUser).mockResolvedValue(first)
  const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false)
  const client = setup()
  await screen.findByText('受保护音乐库')
  fireEvent.click(screen.getByRole('button', { name: '退出登录' }))
  expect(confirm).toHaveBeenCalledWith('确定退出登录？')
  expect(api.logout).not.toHaveBeenCalled()
  expect(screen.getByText('受保护音乐库')).toBeTruthy()
  expect(client.getQueryCache().getAll()).toHaveLength(1)
})

it('does not recheck identity when returning to the page', async () => {
  vi.mocked(api.currentUser).mockResolvedValue(first)
  const client = setup()
  await screen.findByText('受保护音乐库')
  vi.mocked(api.currentUser).mockResolvedValue({ id: 'second', isDefault: false })
  await act(async () => {
    fireEvent.focus(window)
    fireEvent(document, new Event('visibilitychange'))
  })
  expect(api.currentUser).toHaveBeenCalledTimes(1)
  expect(initializePlayerSession).toHaveBeenCalledTimes(1)
  expect(initializePlayerSession).toHaveBeenLastCalledWith(first)
  expect(client.getQueryCache().getAll()).toHaveLength(1)
})

it('shows the ICP record linked to the filing system on the login screen only', async () => {
  vi.mocked(api.currentUser).mockRejectedValue(new APIError('请先登录', 401))
  vi.mocked(api.login).mockResolvedValue(first)
  setup({ beianNumber: '示例ICP备00000000号-1' })
  const link = await screen.findByRole('link', { name: '示例ICP备00000000号-1' })
  expect(link.getAttribute('href')).toBe('https://beian.miit.gov.cn/')
  expect(link.closest('.login-screen')).not.toBeNull()
  fireEvent.change(screen.getByRole('textbox', { name: '账号' }), { target: { value: 'account' } })
  fireEvent.click(screen.getByRole('button', { name: '登录' }))
  await screen.findByText('受保护音乐库')
  expect(screen.queryByRole('link', { name: '示例ICP备00000000号-1' })).toBeNull()
})

it('renders no record area when the server has no ICP number configured', async () => {
  vi.mocked(api.currentUser).mockRejectedValue(new APIError('请先登录', 401))
  setup()
  await screen.findByRole('textbox', { name: '账号' })
  expect(document.querySelector('.login-beian')).toBeNull()
})

it('keeps the login form usable when the site info request fails', async () => {
  vi.mocked(api.currentUser).mockRejectedValue(new APIError('请先登录', 401))
  setup(new Error('offline'))
  await screen.findByRole('textbox', { name: '账号' })
  expect(document.querySelector('.login-beian')).toBeNull()
  expect(screen.queryByRole('alert')).toBeNull()
})

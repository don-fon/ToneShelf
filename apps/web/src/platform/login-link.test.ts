import { afterEach, expect, it, vi } from 'vitest'
import { takeLoginAccount } from './login-link'

afterEach(() => { window.history.replaceState(null, '', '/'); vi.restoreAllMocks() })

it('consumes account once while preserving other query values, hash and history state', () => {
  window.history.replaceState({ kept: 1 }, '', '/?view=lyrics&account=guest&sort=title#now')
  expect(takeLoginAccount()).toBe('guest')
  expect(location.search).toBe('?view=lyrics&sort=title')
  expect(location.hash).toBe('#now')
  expect(history.state).toEqual({ kept: 1 })
  expect(takeLoginAccount()).toBeUndefined()
})

it('decodes Unicode and special characters without normalizing the credential', () => {
  const value = ' 中文+Guest & '
  window.history.replaceState(null, '', '/?account=' + encodeURIComponent(value))
  expect(takeLoginAccount()).toBe(value)
  expect(location.search).toBe('')
})

it('removes empty and repeated account parameters and uses the first value', () => {
  window.history.replaceState(null, '', '/?account=&account=guest&keep=1')
  expect(takeLoginAccount()).toBeUndefined()
  expect(location.search).toBe('?keep=1')
  window.history.replaceState(null, '', '/?account=guest&account=other')
  expect(takeLoginAccount()).toBe('guest')
  expect(location.search).toBe('')
})

it('leaves URLs without account unchanged', () => {
  window.history.replaceState(null, '', '/?view=lyrics#now')
  const replace = vi.spyOn(history, 'replaceState')
  expect(takeLoginAccount()).toBeUndefined()
  expect(replace).not.toHaveBeenCalled()
})

import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { reactive, ref } from 'vue'
import VersionBadge from '../VersionBadge.vue'
import type { ReleaseInfo, RollbackVersionInfo, UpdateResult } from '@/api/admin/system'

const { mockPerformUpdate, mockRollback, mockGetRollbackVersions, mockCopyToClipboard } =
  vi.hoisted(() => ({
    mockPerformUpdate: vi.fn(),
    mockRollback: vi.fn(),
    mockGetRollbackVersions: vi.fn(),
    mockCopyToClipboard: vi.fn()
  }))

const EXPECTED_COMPOSE_COMMAND =
  'docker compose pull sub2api && docker compose up -d --no-deps sub2api'

const mockAuthStore = reactive({
  isAdmin: true
})

interface MockAppStoreState {
  versionLoading: boolean
  currentVersion: string
  latestVersion: string
  hasUpdate: boolean
  inPlaceUpdateSupported: boolean
  versionWarning: string
  releaseInfo: ReleaseInfo | null
  buildType: string
  fetchVersion: Mock
  clearVersionCache: Mock
}

function createDefaultReleaseInfo(version = '0.2.22-fork.23'): ReleaseInfo {
  return {
    name: `Sub2API ${version} (Simple)`,
    body: '',
    published_at: '2026-12-27T15:00:43Z',
    html_url: `https://github.com/Syh1906/sub2api/releases/tag/v${version}`
  }
}

function createDeferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

const mockAppStore = reactive<MockAppStoreState>({
  versionLoading: false,
  currentVersion: '0.2.22-fork.23',
  latestVersion: '0.2.22-fork.23',
  hasUpdate: false,
  inPlaceUpdateSupported: false,
  versionWarning: '',
  releaseInfo: createDefaultReleaseInfo(),
  buildType: 'release',
  fetchVersion: vi.fn(),
  clearVersionCache: vi.fn()
})

vi.mock('vue-i18n', () => ({
  useI18n: () => ({
    t: (key: string) => key
  })
}))

vi.mock('@/stores', () => ({
  useAuthStore: () => mockAuthStore,
  useAppStore: () => mockAppStore
}))

vi.mock('@/api/admin/system', () => ({
  performUpdate: mockPerformUpdate,
  restartService: vi.fn(),
  getRollbackVersions: mockGetRollbackVersions,
  rollback: mockRollback
}))

vi.mock('@/composables/useClipboard', () => ({
  useClipboard: () => ({
    copied: ref(false),
    copyToClipboard: (text: string) => mockCopyToClipboard(text)
  })
}))

enableAutoUnmount(afterEach)

function mountBadge(version = '0.2.22-fork.23') {
  return mount(VersionBadge, {
    props: { version },
    global: {
      stubs: {
        Icon: true,
        Transition: false
      }
    }
  })
}

describe('VersionBadge', () => {
  beforeEach(() => {
    vi.resetAllMocks()
    mockCopyToClipboard.mockResolvedValue(true)
    mockAuthStore.isAdmin = true
    mockAppStore.versionLoading = false
    mockAppStore.currentVersion = '0.2.22-fork.23'
    mockAppStore.latestVersion = '0.2.22-fork.23'
    mockAppStore.hasUpdate = false
    mockAppStore.inPlaceUpdateSupported = false
    mockAppStore.versionWarning = ''
    mockAppStore.releaseInfo = createDefaultReleaseInfo('0.2.22-fork.23')
    mockAppStore.buildType = 'release'
    mockAppStore.fetchVersion = vi.fn().mockResolvedValue(undefined)
    mockAppStore.clearVersionCache = vi.fn()
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('shows two-step GHCR rollback guidance without in-place buttons for simple releases and scopes copied state per target', async () => {
    vi.useFakeTimers()
    mockGetRollbackVersions.mockResolvedValue({
      versions: [
        {
          version: '0.2.22-fork.22',
          published_at: '2026-12-24T11:36:35Z',
          html_url: 'https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.22',
          in_place_supported: false
        },
        {
          version: '0.2.22-fork.21',
          published_at: '2026-12-20T10:00:00Z',
          html_url: 'https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.21',
          in_place_supported: false
        }
      ]
    })

    const wrapper = mountBadge()
    await wrapper.find('button').trigger('click')

    const rollbackToggle = wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('version.rollback'))
    expect(rollbackToggle).toBeDefined()
    await rollbackToggle!.trigger('click')
    await flushPromises()

    const v22Btn = wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('v0.2.22-fork.22'))
    expect(v22Btn).toBeDefined()
    await v22Btn!.trigger('click')

    expect(wrapper.get('[data-testid="rollback-docker-image"]').text()).toBe(
      'ghcr.io/syh1906/sub2api:0.2.22-fork.22'
    )
    expect(wrapper.get('[data-testid="rollback-docker-cmd"]').text()).toBe(EXPECTED_COMPOSE_COMMAND)
    expect(wrapper.text()).toContain('version.deployDocker')
    expect(wrapper.text()).not.toContain('install.sh')
    expect(wrapper.text()).not.toContain('Wei-Shaw/sub2api')
    expect(wrapper.text()).not.toContain('version.rollbackWarning')
    expect(wrapper.text()).not.toContain('version.rollbackConfirm')

    // Copy image ref, then quickly copy compose command: the first timer must not prematurely clear the second feedback
    await wrapper.get('[data-testid="copy-rollback-image"]').trigger('click')
    await flushPromises()
    expect(mockCopyToClipboard).toHaveBeenCalledWith('ghcr.io/syh1906/sub2api:0.2.22-fork.22')
    expect(wrapper.get('[data-testid="copy-rollback-image"]').text()).toContain('version.copied')
    expect(wrapper.get('[data-testid="copy-rollback-cmd"]').text()).toContain('version.copyCommand')

    vi.advanceTimersByTime(1500)
    await wrapper.get('[data-testid="copy-rollback-cmd"]').trigger('click')
    await flushPromises()
    expect(mockCopyToClipboard).toHaveBeenCalledWith(EXPECTED_COMPOSE_COMMAND)
    expect(wrapper.get('[data-testid="copy-rollback-cmd"]').text()).toContain('version.copied')

    vi.advanceTimersByTime(1000)
    await flushPromises()
    expect(wrapper.get('[data-testid="copy-rollback-cmd"]').text()).toContain('version.copied')
    vi.advanceTimersByTime(1100)
    await flushPromises()
    expect(wrapper.get('[data-testid="copy-rollback-cmd"]').text()).toContain('version.copyCommand')

    // Switching target clears prior copied indicator
    await wrapper.get('[data-testid="copy-rollback-image"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="copy-rollback-image"]').text()).toContain('version.copied')
    const v21Btn = wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('v0.2.22-fork.21'))
    expect(v21Btn).toBeDefined()
    await v21Btn!.trigger('click')
    expect(wrapper.get('[data-testid="rollback-docker-image"]').text()).toBe(
      'ghcr.io/syh1906/sub2api:0.2.22-fork.21'
    )
    expect(wrapper.get('[data-testid="copy-rollback-image"]').text()).toContain(
      'version.copyCommand'
    )
  })

  it('retains in-place update and rollback controls when backend reports in_place_supported', async () => {
    mockAppStore.hasUpdate = true
    mockAppStore.latestVersion = '0.2.22-fork.24'
    mockAppStore.inPlaceUpdateSupported = true
    mockAppStore.releaseInfo = createDefaultReleaseInfo('0.2.22-fork.24')
    mockPerformUpdate.mockResolvedValue({ message: 'ok', need_restart: true })

    const wrapper = mountBadge()
    await wrapper.find('button').trigger('click')

    const updateBtn = wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('version.updateNow'))
    expect(updateBtn).toBeDefined()
    await updateBtn!.trigger('click')
    await flushPromises()
    expect(mockPerformUpdate).toHaveBeenCalledTimes(1)
    expect(wrapper.text()).toContain('version.updateComplete')
    expect(wrapper.text()).toContain('version.restartNow')
  })

  it('clears prior update error when a subsequent in-place rollback succeeds', async () => {
    mockAppStore.hasUpdate = true
    mockAppStore.latestVersion = '0.2.22-fork.24'
    mockAppStore.inPlaceUpdateSupported = true
    mockPerformUpdate.mockRejectedValueOnce(new Error('download timed out'))
    mockGetRollbackVersions.mockResolvedValue({
      versions: [
        {
          version: '0.2.22-fork.22',
          published_at: '2026-12-24T11:36:35Z',
          html_url: 'https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.22',
          in_place_supported: true
        }
      ]
    })
    mockRollback.mockResolvedValueOnce({ message: 'rolled back', need_restart: true })

    const wrapper = mountBadge()
    await wrapper.find('button').trigger('click')

    // 1. Trigger in-place update failure -> sets updateError
    await wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('version.updateNow'))!
      .trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('version.updateFailed')

    // 2. Rollback remains accessible and succeeds -> must clear stale updateError and show restart prompt
    await wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('version.rollback'))!
      .trigger('click')
    await flushPromises()
    await wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('v0.2.22-fork.22'))!
      .trigger('click')
    await wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('version.rollbackConfirm'))!
      .trigger('click')
    await flushPromises()

    expect(wrapper.text()).not.toContain('version.updateFailed')
    expect(wrapper.text()).toContain('version.rollbackComplete')
    expect(wrapper.text()).toContain('version.restartNow')
  })

  it('prevents concurrent in-place update and in-place rollback in both directions', async () => {
    mockAppStore.hasUpdate = true
    mockAppStore.latestVersion = '0.2.22-fork.24'
    mockAppStore.inPlaceUpdateSupported = true
    mockGetRollbackVersions.mockResolvedValue({
      versions: [
        {
          version: '0.2.22-fork.22',
          published_at: '2026-12-24T11:36:35Z',
          html_url: 'https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.22',
          in_place_supported: true
        }
      ]
    })

    // Direction 1: update in flight disables rollback confirm button
    const pendingUpdate = createDeferred<UpdateResult>()
    mockPerformUpdate.mockReturnValueOnce(pendingUpdate.promise)
    const wrapper1 = mountBadge()
    await wrapper1.find('button').trigger('click')
    await wrapper1
      .findAll('button')
      .find((btn) => btn.text().includes('version.rollback'))!
      .trigger('click')
    await flushPromises()
    await wrapper1
      .findAll('button')
      .find((btn) => btn.text().includes('v0.2.22-fork.22'))!
      .trigger('click')

    await wrapper1
      .findAll('button')
      .find((btn) => btn.text().includes('version.updateNow'))!
      .trigger('click')
    const rollbackConfirmDuringUpdate = wrapper1
      .findAll('button')
      .find((btn) => btn.text().includes('version.rollbackConfirm'))!
    expect(rollbackConfirmDuringUpdate.attributes('disabled')).toBeDefined()
    await rollbackConfirmDuringUpdate.trigger('click')
    expect(mockRollback).not.toHaveBeenCalled()
    pendingUpdate.resolve({ message: 'ok', need_restart: true })
    await flushPromises()

    // Direction 2: rollback in flight disables update button
    const pendingRollback = createDeferred<UpdateResult>()
    mockRollback.mockReturnValueOnce(pendingRollback.promise)
    const wrapper2 = mountBadge()
    await wrapper2.find('button').trigger('click')
    await wrapper2
      .findAll('button')
      .find((btn) => btn.text().includes('version.rollback'))!
      .trigger('click')
    await flushPromises()
    await wrapper2
      .findAll('button')
      .find((btn) => btn.text().includes('v0.2.22-fork.22'))!
      .trigger('click')

    await wrapper2
      .findAll('button')
      .find((btn) => btn.text().includes('version.rollbackConfirm'))!
      .trigger('click')
    const updateBtnDuringRollback = wrapper2
      .findAll('button')
      .find((btn) => btn.text().includes('version.updateNow'))!
    expect(updateBtnDuringRollback.attributes('disabled')).toBeDefined()
    await updateBtnDuringRollback.trigger('click')
    expect(mockPerformUpdate).toHaveBeenCalledTimes(1)
    pendingRollback.resolve({ message: 'ok', need_restart: true })
    await flushPromises()
  })

  it('shows GHCR update guide instead of doomed update button when an update is available on a simple release, while keeping rollback accessible', async () => {
    mockAppStore.hasUpdate = true
    mockAppStore.latestVersion = '0.2.22-fork.24'
    mockAppStore.inPlaceUpdateSupported = false
    mockAppStore.releaseInfo = createDefaultReleaseInfo('0.2.22-fork.24')
    mockGetRollbackVersions.mockResolvedValue({
      versions: [
        {
          version: '0.2.22-fork.22',
          published_at: '2026-12-24T11:36:35Z',
          html_url: 'https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.22',
          in_place_supported: false
        }
      ]
    })

    const wrapper = mountBadge()
    await wrapper.find('button').trigger('click')

    expect(wrapper.text()).not.toContain('version.updateNow')
    expect(wrapper.get('[data-testid="update-docker-image"]').text()).toBe(
      'ghcr.io/syh1906/sub2api:0.2.22-fork.24'
    )
    expect(wrapper.get('[data-testid="update-docker-cmd"]').text()).toBe(EXPECTED_COMPOSE_COMMAND)
    const releaseLink = wrapper.find('a')
    expect(releaseLink.attributes('href')).toBe(
      'https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.24'
    )

    // Rollback entry stays accessible even when an update is available
    const rollbackToggle = wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('version.rollback'))
    expect(rollbackToggle).toBeDefined()
    await rollbackToggle!.trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('v0.2.22-fork.22')
  })

  it('shows warning instead of up-to-date checkmark when version check returns a warning', async () => {
    mockAppStore.hasUpdate = false
    mockAppStore.versionWarning = 'GitHub API returned 403'
    mockAppStore.releaseInfo = null

    const wrapper = mountBadge()
    await wrapper.find('button').trigger('click')

    expect(wrapper.find('[data-testid="version-up-to-date-check"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('version.upToDate')
    expect(wrapper.text()).toContain('version.checkFailed')
    expect(wrapper.get('[data-testid="version-check-warning"]').text()).toContain(
      'GitHub API returned 403'
    )
  })

  it('discards stale rollback version responses after refresh resets rollback state', async () => {
    const firstPending = createDeferred<{ versions: RollbackVersionInfo[] }>()
    mockGetRollbackVersions
      .mockReturnValueOnce(firstPending.promise)
      .mockResolvedValueOnce({
        versions: [
          {
            version: '0.2.22-fork.22',
            published_at: '2026-12-24T11:36:35Z',
            html_url: 'https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.22',
            in_place_supported: false
          }
        ]
      })

    const wrapper = mountBadge()
    await wrapper.find('button').trigger('click')
    await wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('version.rollback'))!
      .trigger('click')

    const refreshBtn = wrapper.find('button[title="version.refresh"]')
    await refreshBtn.trigger('click')
    await flushPromises()

    firstPending.resolve({
      versions: [
        {
          version: '0.2.22-fork.19',
          published_at: '2026-12-10T00:00:00Z',
          html_url: 'https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.19',
          in_place_supported: false
        }
      ]
    })
    await flushPromises()

    await wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('version.rollback'))!
      .trigger('click')
    await flushPromises()
    expect(mockGetRollbackVersions).toHaveBeenCalledTimes(2)
    expect(wrapper.text()).toContain('v0.2.22-fork.22')
    expect(wrapper.text()).not.toContain('v0.2.22-fork.19')
  })

  it('hides admin dropdown for non-admin users and shows source hint for source builds', async () => {
    mockAuthStore.isAdmin = false
    const nonAdmin = mountBadge()
    expect(mockAppStore.fetchVersion).not.toHaveBeenCalled()
    expect(nonAdmin.find('button').exists()).toBe(false)
    expect(nonAdmin.text()).toBe('v0.2.22-fork.23')

    mockAuthStore.isAdmin = true
    mockAppStore.buildType = 'source'
    const sourceWrapper = mountBadge()
    await sourceWrapper.find('button').trigger('click')
    await sourceWrapper
      .findAll('button')
      .find((btn) => btn.text().includes('version.rollback'))!
      .trigger('click')
    await flushPromises()
    expect(mockGetRollbackVersions).not.toHaveBeenCalled()
    expect(sourceWrapper.text()).toContain('version.rollbackSourceHint')
  })
})

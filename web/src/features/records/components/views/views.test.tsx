import { describe, expect, it, vi } from 'vitest'
import { render } from 'vitest-browser-react'
import { userEvent } from 'vitest/browser'
import { type Alarm, type Capture, type Recognition } from '../../data/schema'
import { AlarmsView } from './alarms-view'
import { CapturesView } from './captures-view'
import { RecognitionsView } from './recognitions-view'

/** `cameraId → 名称` 解析器替身：记录行只存 ID，展示层必须解析成名称 */
const camNames = (cameraId: string) =>
  ({ 'cam-gate': '南门枪机', 'cam-perimeter': '北墙球机' })[cameraId] ??
  (cameraId === 'cam-lane' ? '东门卡口' : undefined)

const sampleRecognitions: Recognition[] = [
  {
    id: 'rec-1',
    cameraId: 'cam-gate',
    algorithmId: 'algo-face',
    pts: 1001,
    trackId: 10,
    personId: 'p-1',
    personExternalId: 'EMP-1',
    personName: 'Alice Zhang',
    matchedFaceId: 'f-1',
    matched: true,
    similarity: 0.95,
    candidates: [],
    faceImagePath: 'faces/face-1.jpg',
    galleryImagePath: 'gallery/p-1.jpg',
    imagePath: 'snapshots/rec-1.jpg',
    box: [0.1, 0.2, 0.3, 0.4],
    bodyBox: [0, 0, 0, 0],
    landmarks: [],
    attributes: {},
    capturedAt: '2026-03-31T10:00:00Z',
    createdAt: '2026-03-31T10:00:01Z',
  },
]

const sampleAlarms: Alarm[] = [
  {
    id: 'alarm-1',
    cameraId: 'cam-perimeter',
    algorithmId: 'algo-intrusion',
    alarmType: 'tripwire',
    score: 0.88,
    box: [0.1, 0.1, 0.5, 0.5],
    imagePath: 'snapshots/alarm-1.jpg',
    cropPath: 'snapshots/alarm-1-crop.jpg',
    extra: {},
    pts: 2002,
    capturedAt: '2026-03-31T10:15:00Z',
    createdAt: '2026-03-31T10:15:01Z',
  },
]

const sampleCaptures: Capture[] = [
  {
    id: 'cap-1',
    cameraId: 'cam-lane',
    algorithmId: 'algo-vehicle',
    algorithmName: '车辆检测',
    algorithmVersion: '1.4.0',
    targetType: 'vehicle',
    trackId: 5,
    score: 0.92,
    box: [0.2, 0.2, 0.6, 0.6],
    landmarks: [],
    cropPath: 'snapshots/cap-1-crop.jpg',
    imagePath: 'snapshots/cap-1.jpg',
    attributes: {},
    pts: 3003,
    capturedAt: '2026-03-31T10:30:00Z',
    createdAt: '2026-03-31T10:30:01Z',
  },
]

describe('Records Views', () => {
  describe('RecognitionsView', () => {
    it('renders grid view with cards and handles onSelect', async () => {
      const handleSelect = vi.fn()
      const { getByText } = await render(
        <RecognitionsView
          items={sampleRecognitions}
          total={1}
          page={1}
          pageSize={20}
          view='grid'
          cameraName={camNames}
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={handleSelect}
          onRetry={vi.fn()}
        />
      )

      const cardName = getByText('Alice Zhang')
      await expect.element(cardName).toBeInTheDocument()
      await userEvent.click(cardName)
      expect(handleSelect).toHaveBeenCalledWith(sampleRecognitions[0])
    })

    it('renders table view with columns and triggers onSelect when clicking row', async () => {
      const handleSelect = vi.fn()
      const { getByRole, getByText } = await render(
        <RecognitionsView
          items={sampleRecognitions}
          total={1}
          page={1}
          pageSize={20}
          view='table'
          cameraName={camNames}
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={handleSelect}
          onRetry={vi.fn()}
        />
      )

      await expect.element(getByRole('table')).toBeInTheDocument()
      await expect.element(getByText('Alice Zhang')).toBeInTheDocument()
      await expect.element(getByText('共 1 条')).toBeInTheDocument()
      await userEvent.click(getByText('Alice Zhang'))
      expect(handleSelect).toHaveBeenCalledWith(sampleRecognitions[0])
    })

    it('falls back to the raw camera id when no resolver is provided', async () => {
      const { getByText } = await render(
        <RecognitionsView
          items={sampleRecognitions}
          total={1}
          page={1}
          pageSize={20}
          view='grid'
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={vi.fn()}
          onRetry={vi.fn()}
        />
      )

      await expect.element(getByText('cam-gate')).toBeInTheDocument()
    })

    it('renders empty state when no items exist in grid and table', async () => {
      const { getByText: getByTextGrid } = await render(
        <RecognitionsView
          items={[]}
          total={0}
          page={1}
          pageSize={20}
          view='grid'
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={vi.fn()}
          onRetry={vi.fn()}
        />
      )

      await expect.element(getByTextGrid('暂无感知记录')).toBeInTheDocument()
      await expect.element(getByTextGrid('共 0 条')).toBeInTheDocument()

      const {
        container,
        getByRole,
        getByText: getByTextTable,
      } = await render(
        <RecognitionsView
          items={[]}
          total={0}
          page={1}
          pageSize={20}
          view='table'
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={vi.fn()}
          onRetry={vi.fn()}
        />
      )

      // 表格与表头必须存在，且 0 条记录时不残留分页条
      await expect.element(getByRole('table')).toBeInTheDocument()
      await expect.element(getByTextTable('抓拍快照')).toBeInTheDocument()
      await expect.element(getByTextTable('抓拍时间')).toBeInTheDocument()
      await expect.element(getByTextTable('摄像机')).toBeInTheDocument()
      // 同页存在 grid 空态，用 container 限定到当前表格视图
      expect(container.textContent).toContain('共 0 条')
      expect(getByTextTable(/Page 1 of/).query()).toBeNull()
    })

    it('renders "-" safely when capturedAt is invalid', async () => {
      const brokenRecord: Recognition = {
        ...sampleRecognitions[0],
        id: 'rec-invalid-time',
        capturedAt: 'not-a-valid-date',
      }
      const { getByText } = await render(
        <RecognitionsView
          items={[brokenRecord]}
          total={1}
          page={1}
          pageSize={20}
          view='table'
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={vi.fn()}
          onRetry={vi.fn()}
        />
      )

      await expect.element(getByText('Alice Zhang')).toBeInTheDocument()
      expect(getByText('-').elements().length).toBeGreaterThanOrEqual(1)
    })
  })

  describe('AlarmsView', () => {
    it('renders alarm card in grid view and table in table view', async () => {
      const handleSelect = vi.fn()
      const { getByText } = await render(
        <AlarmsView
          items={sampleAlarms}
          total={1}
          page={1}
          pageSize={20}
          view='grid'
          cameraName={camNames}
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={handleSelect}
          onRetry={vi.fn()}
        />
      )

      await expect.element(getByText('北墙球机')).toBeInTheDocument()
      expect(getByText('cam-perimeter').query()).toBeNull()
    })
  })

  describe('CapturesView', () => {
    it('renders capture card and triggers select', async () => {
      const handleSelect = vi.fn()
      const { getByText } = await render(
        <CapturesView
          items={sampleCaptures}
          total={1}
          page={1}
          pageSize={20}
          view='grid'
          cameraName={camNames}
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={handleSelect}
          onRetry={vi.fn()}
        />
      )

      await expect.element(getByText('东门卡口')).toBeInTheDocument()
      expect(getByText('cam-lane').query()).toBeNull()
    })

    it('renders capture table view with trackId', async () => {
      const { getByRole, getByText } = await render(
        <CapturesView
          items={sampleCaptures}
          total={1}
          page={1}
          pageSize={20}
          view='table'
          cameraName={camNames}
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={vi.fn()}
          onRetry={vi.fn()}
        />
      )

      await expect.element(getByRole('table')).toBeInTheDocument()
      await expect.element(getByText('#5')).toBeInTheDocument()
      await expect.element(getByText('东门卡口')).toBeInTheDocument()
    })

    it('shows both vehicle images in grid cards and opens details', async () => {
      const handleSelect = vi.fn()
      const { getByRole } = await render(
        <CapturesView
          items={sampleCaptures}
          total={1}
          page={1}
          pageSize={20}
          view='grid'
          mode='vehicles'
          cameraName={camNames}
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={handleSelect}
          onRetry={vi.fn()}
        />
      )

      await expect
        .element(getByRole('img', { name: '车辆全景抓拍' }))
        .toBeInTheDocument()
      await expect
        .element(getByRole('img', { name: '车辆裁剪抓拍' }))
        .toBeInTheDocument()
      await userEvent.click(getByRole('button', { name: '查看车辆详情' }))
      expect(handleSelect).toHaveBeenCalledWith(sampleCaptures[0])
    })

    it('shows paired image evidence in vehicle table without vehicle attributes columns', async () => {
      const { getByRole, getByText } = await render(
        <CapturesView
          items={sampleCaptures}
          total={1}
          page={1}
          pageSize={20}
          view='table'
          mode='vehicles'
          cameraName={camNames}
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={vi.fn()}
          onRetry={vi.fn()}
        />
      )

      await expect.element(getByRole('table')).toBeInTheDocument()
      await expect.element(getByText('图像证据')).toBeInTheDocument()
      await expect.element(getByText('全景图')).toBeInTheDocument()
      await expect.element(getByText('车辆裁剪图')).toBeInTheDocument()
      await expect.element(getByText('东门卡口')).toBeInTheDocument()
    })

    it('shows the algorithm snapshot in the captures table', async () => {
      // 迁移 000016 之前 captures 根本没有算法归属列，抓拍列表无法按算法归因。
      const { getByText } = await render(
        <CapturesView
          items={sampleCaptures}
          total={1}
          page={1}
          pageSize={20}
          view='table'
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={vi.fn()}
          onRetry={vi.fn()}
        />
      )

      // 优先展示名称+版本，而不是裸 ID。
      await expect.element(getByText('车辆检测 v1.4.0')).toBeInTheDocument()
    })

    it('falls back to the id when the capture has no algorithm snapshot', async () => {
      // 迁移 000016 之前写入的历史抓拍没有快照，只能显示 ID（或 '-'）。
      const legacyCapture: Capture = {
        ...sampleCaptures[0],
        id: 'cap-legacy',
        algorithmId: 'algo-legacy',
        algorithmName: undefined,
        algorithmVersion: undefined,
      }
      const { getByText } = await render(
        <CapturesView
          items={[legacyCapture]}
          total={1}
          page={1}
          pageSize={20}
          view='table'
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={vi.fn()}
          onRetry={vi.fn()}
        />
      )

      await expect.element(getByText('algo-legacy')).toBeInTheDocument()
    })
  })

  /**
   * 分页接线：点「下一页」只能触发一次路由跳转。
   *
   * 三个 View 曾经在 onPaginationChange 里同时调用 onPageChange 与
   * onPageSizeChange，而父级 onPageSizeChange 会把 page 归 1 —— 页码先写成 2
   * 又被写回 1，翻页在界面上完全无反应，后端日志却一切正常。
   */
  describe('pagination wiring', () => {
    /** 分页条容器是 overflow-clip，按钮可能被裁切导致命中测试落到 <html>，直接派发原生 click。 */
    const clickNextPage = async (
      getByRole: (
        role: string,
        options: { name: RegExp }
      ) => {
        element: () => Element
      }
    ) => {
      const next = getByRole('button', { name: /下一页|next page/i })
      ;(next.element() as HTMLButtonElement).click()
    }

    it('RecognitionsView翻页只触发 onPageChange', async () => {
      const onPageChange = vi.fn()
      const onPageSizeChange = vi.fn()
      const { getByRole } = await render(
        <RecognitionsView
          items={[]}
          total={100}
          page={1}
          pageSize={20}
          view='table'
          isLoading={false}
          isError={false}
          onPageChange={onPageChange}
          onPageSizeChange={onPageSizeChange}
          onSelect={vi.fn()}
          onRetry={vi.fn()}
        />
      )

      await clickNextPage(getByRole)

      expect(onPageChange).toHaveBeenCalledExactlyOnceWith(2)
      expect(onPageSizeChange).not.toHaveBeenCalled()
    })

    it('AlarmsView翻页只触发 onPageChange', async () => {
      const onPageChange = vi.fn()
      const onPageSizeChange = vi.fn()
      const { getByRole } = await render(
        <AlarmsView
          items={[]}
          total={100}
          page={1}
          pageSize={20}
          view='table'
          isLoading={false}
          isError={false}
          onPageChange={onPageChange}
          onPageSizeChange={onPageSizeChange}
          onSelect={vi.fn()}
          onRetry={vi.fn()}
        />
      )

      await clickNextPage(getByRole)

      expect(onPageChange).toHaveBeenCalledExactlyOnceWith(2)
      expect(onPageSizeChange).not.toHaveBeenCalled()
    })

    it('CapturesView翻页只触发 onPageChange', async () => {
      const onPageChange = vi.fn()
      const onPageSizeChange = vi.fn()
      const { getByRole } = await render(
        <CapturesView
          mode='captures'
          items={[]}
          total={100}
          page={1}
          pageSize={20}
          view='table'
          isLoading={false}
          isError={false}
          onPageChange={onPageChange}
          onPageSizeChange={onPageSizeChange}
          onSelect={vi.fn()}
          onRetry={vi.fn()}
        />
      )

      await clickNextPage(getByRole)

      expect(onPageChange).toHaveBeenCalledExactlyOnceWith(2)
      expect(onPageSizeChange).not.toHaveBeenCalled()
    })
  })

  describe('Selection Support', () => {
    it('triggers onToggleSelect when row checkbox is clicked without triggering onSelect', async () => {
      const handleToggleSelect = vi.fn()
      const handleSelect = vi.fn()
      const { getByRole } = await render(
        <RecognitionsView
          items={sampleRecognitions}
          total={1}
          page={1}
          pageSize={20}
          view='table'
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={handleSelect}
          onRetry={vi.fn()}
          isSelected={(id) => id === 'rec-1'}
          onToggleSelect={handleToggleSelect}
        />
      )

      const rowCheckbox = getByRole('checkbox', { name: '选择记录 rec-1' })
      await expect.element(rowCheckbox).toBeInTheDocument()
      await userEvent.click(rowCheckbox)

      expect(handleToggleSelect).toHaveBeenCalledExactlyOnceWith(
        sampleRecognitions[0]
      )
      expect(handleSelect).not.toHaveBeenCalled()
    })

    it('triggers onToggleSelect exactly once when grid card checkbox is clicked without triggering onSelect', async () => {
      const handleToggleSelect = vi.fn()
      const handleSelect = vi.fn()
      const { getByRole } = await render(
        <RecognitionsView
          items={sampleRecognitions}
          total={1}
          page={1}
          pageSize={20}
          view='grid'
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={handleSelect}
          onRetry={vi.fn()}
          isSelected={() => false}
          onToggleSelect={handleToggleSelect}
        />
      )

      const cardCheckbox = getByRole('checkbox', { name: '选择记录 rec-1' })
      await expect.element(cardCheckbox).toBeInTheDocument()
      await userEvent.click(cardCheckbox)

      expect(handleToggleSelect).toHaveBeenCalledExactlyOnceWith(
        sampleRecognitions[0]
      )
      expect(handleSelect).not.toHaveBeenCalled()
    })

    it('triggers onToggleSelectAll when header checkbox is clicked', async () => {
      const handleToggleSelectAll = vi.fn()
      const { getByRole } = await render(
        <AlarmsView
          items={sampleAlarms}
          total={1}
          page={1}
          pageSize={20}
          view='table'
          isLoading={false}
          isError={false}
          onPageChange={vi.fn()}
          onPageSizeChange={vi.fn()}
          onSelect={vi.fn()}
          onRetry={vi.fn()}
          onToggleSelectAll={handleToggleSelectAll}
        />
      )

      const selectAll = getByRole('checkbox', { name: '全选当前页' })
      await userEvent.click(selectAll)

      expect(handleToggleSelectAll).toHaveBeenCalled()
    })

    it('keeps header and row checkbox horizontal positions identical across all tabs in table view', async () => {
      const measure = async (
        node: React.ReactElement,
        expectRowCheckbox = true
      ) => {
        const { getByRole, unmount } = await render(
          <div style={{ width: 1200 }}>{node}</div>
        )
        const selectAll = getByRole('checkbox', { name: '全选当前页' })
        const selectAllRect = selectAll.element().getBoundingClientRect()
        const thRect = selectAll
          .element()
          .closest('th')!
          .getBoundingClientRect()
        const rowLeft = expectRowCheckbox
          ? getByRole('checkbox', { name: /选择记录/ })
              .element()
              .getBoundingClientRect().left
          : selectAllRect.left
        await unmount()
        return {
          thWidth: thRect.width,
          selectAllLeft: selectAllRect.left,
          rowLeft,
        }
      }

      const noop = vi.fn()
      const rec = await measure(
        <RecognitionsView
          items={sampleRecognitions}
          total={1}
          page={1}
          pageSize={20}
          view='table'
          cameraName={camNames}
          isLoading={false}
          isError={false}
          onPageChange={noop}
          onPageSizeChange={noop}
          onSelect={noop}
          onRetry={noop}
        />
      )
      const alarm = await measure(
        <AlarmsView
          items={sampleAlarms}
          total={1}
          page={1}
          pageSize={20}
          view='table'
          cameraName={camNames}
          isLoading={false}
          isError={false}
          onPageChange={noop}
          onPageSizeChange={noop}
          onSelect={noop}
          onRetry={noop}
        />
      )
      const cap = await measure(
        <CapturesView
          mode='captures'
          items={sampleCaptures}
          total={1}
          page={1}
          pageSize={20}
          view='table'
          cameraName={camNames}
          isLoading={false}
          isError={false}
          onPageChange={noop}
          onPageSizeChange={noop}
          onSelect={noop}
          onRetry={noop}
        />
      )
      const veh = await measure(
        <CapturesView
          mode='vehicles'
          items={sampleCaptures}
          total={1}
          page={1}
          pageSize={20}
          view='table'
          cameraName={camNames}
          isLoading={false}
          isError={false}
          onPageChange={noop}
          onPageSizeChange={noop}
          onSelect={noop}
          onRetry={noop}
        />
      )
      const empty = await measure(
        <RecognitionsView
          items={[]}
          total={0}
          page={1}
          pageSize={20}
          view='table'
          cameraName={camNames}
          isLoading={false}
          isError={false}
          onPageChange={noop}
          onPageSizeChange={noop}
          onSelect={noop}
          onRetry={noop}
        />,
        false
      )
      const loading = await measure(
        <AlarmsView
          items={[]}
          total={0}
          page={1}
          pageSize={5}
          view='table'
          cameraName={camNames}
          isLoading={true}
          isError={false}
          onPageChange={noop}
          onPageSizeChange={noop}
          onSelect={noop}
          onRetry={noop}
        />,
        false
      )

      expect(rec.thWidth).toBe(40)
      expect(alarm).toEqual(rec)
      expect(cap).toEqual(rec)
      expect(veh).toEqual(rec)
      expect(empty).toEqual(rec)
      expect(loading).toEqual(rec)
    })
  })
})

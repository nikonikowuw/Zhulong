import { describe, expect, it } from 'vitest'
import {
  buildSpatialGridData,
  buildTopologyGraphData,
  clampPixelRatio,
  resolveIsDarkMode,
  TOPOLOGY_PALETTES,
} from './terrain-config'

describe('terrain-config', () => {
  it('clampPixelRatio 将设备像素比限制在 [1, 2] 区间并处理异常值', () => {
    expect(clampPixelRatio(0)).toBe(1)
    expect(clampPixelRatio(-2)).toBe(1)
    expect(clampPixelRatio(Number.NaN)).toBe(1)
    expect(clampPixelRatio(1.25)).toBe(1.25)
    expect(clampPixelRatio(3)).toBe(2)
  })

  it('resolveIsDarkMode 优先读取根节点 dark / light 类名', () => {
    const darkEl = document.createElement('div')
    darkEl.classList.add('dark')
    expect(resolveIsDarkMode(darkEl)).toBe(true)

    const lightEl = document.createElement('div')
    lightEl.classList.add('light')
    expect(resolveIsDarkMode(lightEl)).toBe(false)
  })

  it('buildSpatialGridData 输出确定性、有限且尺寸匹配的透视网格缓冲', () => {
    const first = buildSpatialGridData(4, 3, 2)
    const second = buildSpatialGridData(4, 3, 2)

    // (4+1 + 3+1) 条线 × 2 段 × 2 端点 = 36 顶点
    expect(first.positions.length).toBe(36 * 3)
    expect(first.uvs.length).toBe(36 * 2)
    expect(first.positions).toEqual(second.positions)
    expect(first.positions.every((v) => Number.isFinite(v))).toBe(true)
    expect(first.uvs.every((v) => v >= 0 && v <= 1)).toBe(true)
    expect(first.crossPositions.length).toBeGreaterThan(0)
  })

  it('buildTopologyGraphData 生成三层边缘算力节点、折角总线与脉冲包缓冲', () => {
    const first = buildTopologyGraphData()
    const second = buildTopologyGraphData()

    expect(first.nodePositions.length).toBe(34 * 3)
    expect(first.nodeMeta.length).toBe(34 * 3)
    expect(first.tracePositions).toEqual(second.tracePositions)
    expect(first.traceProgress.every((v) => v >= 0 && v <= 1)).toBe(true)

    const traceVertexCount = first.tracePositions.length / 3
    expect(traceVertexCount % 4).toBe(0)
    expect(first.traceProgress.length).toBe(traceVertexCount)
    expect(first.traceMeta.length).toBe(traceVertexCount * 3)

    const pulseCount = first.pulseMeta.length / 4
    expect(pulseCount).toBe((traceVertexCount / 4) * 2)
    expect(first.pulseP0.length).toBe(pulseCount * 3)
    expect(first.pulseP1.length).toBe(pulseCount * 3)
    expect(first.pulseP2.length).toBe(pulseCount * 3)
    expect(first.pulseP0.every((v) => Number.isFinite(v))).toBe(true)
  })

  it('深浅两套色板透明度保持在有效区间', () => {
    for (const palette of [TOPOLOGY_PALETTES.light, TOPOLOGY_PALETTES.dark]) {
      expect(palette.gridOpacity).toBeGreaterThan(0)
      expect(palette.gridOpacity).toBeLessThanOrEqual(1)
      expect(palette.traceOpacity).toBeGreaterThan(0)
      expect(palette.traceOpacity).toBeLessThanOrEqual(1)
      expect(palette.nodeOpacity).toBeGreaterThan(0)
      expect(palette.nodeOpacity).toBeLessThanOrEqual(1)
      expect(palette.pulseOpacity).toBeGreaterThan(0)
      expect(palette.pulseOpacity).toBeLessThanOrEqual(1)
    }
  })
})

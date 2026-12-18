export interface TopologyPalette {
  grid: string
  traceBase: string
  traceActive: string
  nodeCore: string
  signal: string
  gridOpacity: number
  traceOpacity: number
  nodeOpacity: number
  pulseOpacity: number
}

interface TopologyPalettes {
  light: TopologyPalette
  dark: TopologyPalette
}

/**
 * 与 `src/styles/theme.css` OKLCH 语义色对齐的双模拓扑色板：
 * - 暗色模式：深海玄青底上的冷蓝算力总线，辅以 `--brand-signal` 激光赤红推理脉冲
 * - 浅色模式：宣纸白底上的青灰精密架构图，保持低干扰度与清晰工程层次
 */
export const TOPOLOGY_PALETTES: TopologyPalettes = {
  dark: {
    grid: '#23446e',
    traceBase: '#335d8f',
    traceActive: '#93c5fd',
    nodeCore: '#f1f5f9',
    signal: '#FF2A54',
    gridOpacity: 0.28,
    traceOpacity: 0.68,
    nodeOpacity: 0.95,
    pulseOpacity: 1.0,
  },
  light: {
    grid: '#cbd5e1',
    traceBase: '#94a3b8',
    traceActive: '#1e293b',
    nodeCore: '#0f172a',
    signal: '#E11D48',
    gridOpacity: 0.4,
    traceOpacity: 0.54,
    nodeOpacity: 0.9,
    pulseOpacity: 0.96,
  },
}

const LATTICE_BOUNDS = {
  width: 44,
  zMin: -18,
  zMax: 10,
  gridY: -2.4,
  gridCols: 20,
  gridRows: 14,
  gridSegments: 12,
} as const

export const STATIC_POSE_TIME = 3.2

export function clampPixelRatio(dpr: number): number {
  if (!Number.isFinite(dpr) || dpr <= 0) {
    return 1
  }
  return Math.min(Math.max(dpr, 1), 2)
}

export function resolveIsDarkMode(root?: HTMLElement | null): boolean {
  const target =
    root ??
    (typeof document !== 'undefined' ? document.documentElement : undefined)

  if (target) {
    if (target.classList.contains('dark')) {
      return true
    }
    if (target.classList.contains('light')) {
      return false
    }
  }

  if (
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function'
  ) {
    return window.matchMedia('(prefers-color-scheme: dark)').matches
  }

  return false
}

function createSeededRandom(seed: number): () => number {
  let state = seed >>> 0
  return () => {
    state = (state * 1664525 + 1013904223) >>> 0
    return state / 0x100000000
  }
}

export interface SpatialGridData {
  positions: Float32Array
  uvs: Float32Array
  crossPositions: Float32Array
}

/**
 * 构建稀疏透视算力参考网格：细分成短线段以便在边缘与中央区域平滑渐隐。
 */
export function buildSpatialGridData(
  cols: number = LATTICE_BOUNDS.gridCols,
  rows: number = LATTICE_BOUNDS.gridRows,
  subdivisions: number = LATTICE_BOUNDS.gridSegments
): SpatialGridData {
  const { width, zMin, zMax, gridY } = LATTICE_BOUNDS
  const xLineCount = rows + 1
  const zLineCount = cols + 1
  const totalSegments = (xLineCount + zLineCount) * subdivisions
  const vertexCount = totalSegments * 2

  const positions = new Float32Array(vertexCount * 3)
  const uvs = new Float32Array(vertexCount * 2)

  let posOffset = 0
  let uvOffset = 0

  // 沿 X 轴延展的纬线
  for (let r = 0; r <= rows; r++) {
    const v = rows > 0 ? r / rows : 0
    const z = zMin + v * (zMax - zMin)

    for (let s = 0; s < subdivisions; s++) {
      const u0 = s / subdivisions
      const u1 = (s + 1) / subdivisions
      const x0 = (u0 - 0.5) * width
      const x1 = (u1 - 0.5) * width

      positions[posOffset++] = x0
      positions[posOffset++] = gridY
      positions[posOffset++] = z
      positions[posOffset++] = x1
      positions[posOffset++] = gridY
      positions[posOffset++] = z

      uvs[uvOffset++] = u0
      uvs[uvOffset++] = v
      uvs[uvOffset++] = u1
      uvs[uvOffset++] = v
    }
  }

  // 沿 Z 轴延展的经线
  for (let c = 0; c <= cols; c++) {
    const u = cols > 0 ? c / cols : 0
    const x = (u - 0.5) * width

    for (let s = 0; s < subdivisions; s++) {
      const v0 = s / subdivisions
      const v1 = (s + 1) / subdivisions
      const z0 = zMin + v0 * (zMax - zMin)
      const z1 = zMin + v1 * (zMax - zMin)

      positions[posOffset++] = x
      positions[posOffset++] = gridY
      positions[posOffset++] = z0
      positions[posOffset++] = x
      positions[posOffset++] = gridY
      positions[posOffset++] = z1

      uvs[uvOffset++] = u
      uvs[uvOffset++] = v0
      uvs[uvOffset++] = u
      uvs[uvOffset++] = v1
    }
  }

  // 隔点放置精简网格锚点
  const crossList: number[] = []
  for (let r = 1; r < rows; r += 2) {
    const v = r / rows
    const z = zMin + v * (zMax - zMin)
    for (let c = 1; c < cols; c += 2) {
      const u = c / cols
      const x = (u - 0.5) * width
      crossList.push(x, gridY + 0.01, z)
    }
  }

  return {
    positions,
    uvs,
    crossPositions: new Float32Array(crossList),
  }
}

interface Vec3 {
  x: number
  y: number
  z: number
}

interface TopologyNode extends Vec3 {
  tier: 0 | 1 | 2
  phase: number
  signal: number
}

interface ChamferRoute {
  p0: Vec3
  p1: Vec3
  p2: Vec3
  splitT: number
  speed: number
  phase: number
  signal: number
}

export interface TopologyGraphData {
  tracePositions: Float32Array
  traceProgress: Float32Array
  traceMeta: Float32Array
  nodePositions: Float32Array
  nodeMeta: Float32Array
  pulseP0: Float32Array
  pulseP1: Float32Array
  pulseP2: Float32Array
  pulseMeta: Float32Array
}

function distanceSq(a: Vec3, b: Vec3): number {
  const dx = a.x - b.x
  const dy = a.y - b.y
  const dz = a.z - b.z
  return dx * dx + dy * dy + dz * dz
}

function distance3(a: Vec3, b: Vec3): number {
  return Math.sqrt(distanceSq(a, b))
}

function makeChamferWaypoint(a: Vec3, b: Vec3): { mid: Vec3; splitT: number } {
  const dx = b.x - a.x
  const dy = b.y - a.y
  const dz = b.z - a.z
  const chamfer = Math.min(Math.abs(dx), Math.abs(dz)) * 0.62

  const mid: Vec3 = {
    x: a.x + Math.sign(dx) * chamfer,
    y: a.y + dy * 0.48,
    z: a.z + Math.sign(dz) * chamfer,
  }

  const len1 = distance3(a, mid)
  const len2 = distance3(mid, b)
  const total = len1 + len2
  const splitT =
    total > 1e-4 ? Math.min(Math.max(len1 / total, 0.12), 0.88) : 0.5

  return { mid, splitT }
}

/**
 * 构建三层边缘算力与视频流汇聚拓扑：
 * - Tier 0（外侧边缘节点，左右翼各 9 个）：模拟分布式前端摄像机/采集端
 * - Tier 1（中继解码节点，左右各 5 个）：模拟硬件解码与预处理通道
 * - Tier 2（中央算力核心脊柱，6 个）：模拟边缘推理汇聚核心，留出居中登录卡片呼吸区
 */
export function buildTopologyGraphData(): TopologyGraphData {
  const rand = createSeededRandom(0x5a68756c)
  const nodes: TopologyNode[] = []

  const tier0Left: number[] = []
  const tier0Right: number[] = []
  const tier1Left: number[] = []
  const tier1Right: number[] = []
  const tier2Core: number[] = []

  // Tier 0：左右两翼边缘接入节点（拉开垂直与纵深跨度，围绕居中卡片展开）
  for (let side = -1; side <= 1; side += 2) {
    for (let i = 0; i < 9; i++) {
      const col = i % 3
      const row = Math.floor(i / 3)
      const baseX = side * (6.2 + col * 3.8 + (rand() - 0.5) * 1.1)
      const baseZ = -11.5 + row * 7.2 + (col - 1) * 1.1 + (rand() - 0.5) * 1.2
      const baseY =
        -1.55 + (2 - row) * 1.45 + col * 0.75 + (rand() - 0.5) * 0.65

      const idx = nodes.length
      nodes.push({
        x: baseX,
        y: baseY,
        z: baseZ,
        tier: 0,
        phase: rand(),
        signal: rand() > 0.68 ? 1 : 0,
      })
      if (side < 0) {
        tier0Left.push(idx)
      } else {
        tier0Right.push(idx)
      }
    }
  }

  // Tier 1：解码与流汇聚节点（分布在中景上下与两侧通道）
  for (let side = -1; side <= 1; side += 2) {
    for (let i = 0; i < 5; i++) {
      const baseX = side * (3.1 + (i % 2) * 2.1 + (rand() - 0.5) * 0.55)
      const baseZ = -9.8 + i * 3.8 + (rand() - 0.5) * 0.75
      const baseY =
        -1.15 + (i % 3) * 1.35 + (i === 0 ? 1.6 : 0) + (rand() - 0.5) * 0.4

      const idx = nodes.length
      nodes.push({
        x: baseX,
        y: baseY,
        z: baseZ,
        tier: 1,
        phase: rand(),
        signal: i === 1 || i === 3 ? 1 : 0,
      })
      if (side < 0) {
        tier1Left.push(idx)
      } else {
        tier1Right.push(idx)
      }
    }
  }

  // Tier 2：中心算力核脊柱（上下呼应居中卡片外缘）
  for (let i = 0; i < 6; i++) {
    const baseX = (i % 2 === 0 ? -1 : 1) * (1.15 + (i % 3) * 0.72)
    const baseZ = -10.2 + i * 2.35
    const baseY = i < 3 ? 2.15 - i * 0.45 : -1.25 + (i - 3) * 0.42

    const idx = nodes.length
    nodes.push({
      x: baseX,
      y: baseY,
      z: baseZ,
      tier: 2,
      phase: rand(),
      signal: i === 1 || i === 4 ? 1 : 0,
    })
    tier2Core.push(idx)
  }

  const routes: ChamferRoute[] = []
  const pushRoute = (fromIdx: number, toIdx: number, speedScale: number) => {
    const a = nodes[fromIdx]
    const b = nodes[toIdx]
    const { mid, splitT } = makeChamferWaypoint(a, b)
    const isSignal = a.signal > 0.5 || b.signal > 0.5 ? 1 : 0
    routes.push({
      p0: a,
      p1: mid,
      p2: b,
      splitT,
      speed: (0.14 + rand() * 0.14) * speedScale,
      phase: rand(),
      signal: isSignal,
    })
  }

  const connectNearest = (
    sources: number[],
    targets: number[],
    linksPerSource: number,
    speedScale: number
  ) => {
    for (const srcIdx of sources) {
      const sorted = [...targets].sort(
        (ta, tb) =>
          distanceSq(nodes[srcIdx], nodes[ta]) -
          distanceSq(nodes[srcIdx], nodes[tb])
      )
      for (let k = 0; k < Math.min(linksPerSource, sorted.length); k++) {
        pushRoute(srcIdx, sorted[k], speedScale)
      }
    }
  }

  // Tier 0 -> Tier 1（每个边缘节点连向最近的 1~2 个中继节点）
  connectNearest(tier0Left, tier1Left, 1, 1.0)
  connectNearest(tier0Right, tier1Right, 1, 1.0)
  // 额外补几条外翼冗余链路增强拓扑网格层次
  for (let i = 0; i < tier0Left.length; i += 3) {
    const sorted = [...tier1Left].sort(
      (ta, tb) =>
        distanceSq(nodes[tier0Left[i]], nodes[ta]) -
        distanceSq(nodes[tier0Left[i]], nodes[tb])
    )
    if (sorted[1] !== undefined) {
      pushRoute(tier0Left[i], sorted[1], 0.9)
    }
  }
  for (let i = 1; i < tier0Right.length; i += 3) {
    const sorted = [...tier1Right].sort(
      (ta, tb) =>
        distanceSq(nodes[tier0Right[i]], nodes[ta]) -
        distanceSq(nodes[tier0Right[i]], nodes[tb])
    )
    if (sorted[1] !== undefined) {
      pushRoute(tier0Right[i], sorted[1], 0.9)
    }
  }

  // Tier 1 -> Tier 2（算力汇聚通道）
  connectNearest(tier1Left, tier2Core, 2, 1.15)
  connectNearest(tier1Right, tier2Core, 2, 1.15)

  // Tier 2 核心骨干互联
  for (let i = 0; i < tier2Core.length - 1; i++) {
    pushRoute(tier2Core[i], tier2Core[i + 1], 1.25)
  }

  // 1) 线段缓冲：每条路径 2 段 = 4 个端点
  const traceVertexCount = routes.length * 4
  const tracePositions = new Float32Array(traceVertexCount * 3)
  const traceProgress = new Float32Array(traceVertexCount)
  const traceMeta = new Float32Array(traceVertexCount * 3)

  let tPos = 0
  let tProg = 0
  let tMeta = 0

  for (const route of routes) {
    const verts: Array<{ pos: Vec3; prog: number }> = [
      { pos: route.p0, prog: 0 },
      { pos: route.p1, prog: route.splitT },
      { pos: route.p1, prog: route.splitT },
      { pos: route.p2, prog: 1 },
    ]
    for (const v of verts) {
      tracePositions[tPos++] = v.pos.x
      tracePositions[tPos++] = v.pos.y
      tracePositions[tPos++] = v.pos.z
      traceProgress[tProg++] = v.prog
      traceMeta[tMeta++] = route.speed
      traceMeta[tMeta++] = route.phase
      traceMeta[tMeta++] = route.signal
    }
  }

  // 2) 节点缓冲
  const nodePositions = new Float32Array(nodes.length * 3)
  const nodeMeta = new Float32Array(nodes.length * 3)
  for (let i = 0; i < nodes.length; i++) {
    const n = nodes[i]
    nodePositions[i * 3] = n.x
    nodePositions[i * 3 + 1] = n.y
    nodePositions[i * 3 + 2] = n.z

    nodeMeta[i * 3] = n.tier / 2
    nodeMeta[i * 3 + 1] = n.phase
    nodeMeta[i * 3 + 2] = n.signal
  }

  // 3) 流式脉冲包：每条路径 2 个错相数据包
  const packetsPerRoute = 2
  const pulseCount = routes.length * packetsPerRoute
  const pulseP0 = new Float32Array(pulseCount * 3)
  const pulseP1 = new Float32Array(pulseCount * 3)
  const pulseP2 = new Float32Array(pulseCount * 3)
  const pulseMeta = new Float32Array(pulseCount * 4)

  let pVec = 0
  let pMeta = 0

  for (const route of routes) {
    for (let j = 0; j < packetsPerRoute; j++) {
      pulseP0[pVec] = route.p0.x
      pulseP0[pVec + 1] = route.p0.y
      pulseP0[pVec + 2] = route.p0.z

      pulseP1[pVec] = route.p1.x
      pulseP1[pVec + 1] = route.p1.y
      pulseP1[pVec + 2] = route.p1.z

      pulseP2[pVec] = route.p2.x
      pulseP2[pVec + 1] = route.p2.y
      pulseP2[pVec + 2] = route.p2.z
      pVec += 3

      pulseMeta[pMeta++] = route.splitT
      pulseMeta[pMeta++] = route.speed
      pulseMeta[pMeta++] = (route.phase + j * 0.5) % 1
      pulseMeta[pMeta++] = j === 0 ? route.signal : 0
    }
  }

  return {
    tracePositions,
    traceProgress,
    traceMeta,
    nodePositions,
    nodeMeta,
    pulseP0,
    pulseP1,
    pulseP2,
    pulseMeta,
  }
}

export const GRID_VERTEX_SHADER = /* glsl */ `
attribute vec2 aUv;

varying float vEdgeFade;
varying float vDepthFade;
varying float vCenterFade;

void main() {
  vec4 mvPosition = modelViewMatrix * vec4(position, 1.0);

  float edgeX = smoothstep(0.0, 0.16, aUv.x) * (1.0 - smoothstep(0.84, 1.0, aUv.x));
  float edgeZ = smoothstep(0.0, 0.18, aUv.y) * (1.0 - smoothstep(0.86, 1.0, aUv.y));
  vEdgeFade = edgeX * edgeZ;
  vDepthFade = smoothstep(34.0, 10.0, -mvPosition.z);

  float centerDist = length(position.xz - vec2(0.0, -2.5));
  vCenterFade = mix(0.42, 1.0, smoothstep(2.5, 9.5, centerDist));

  gl_Position = projectionMatrix * mvPosition;
}
`

export const GRID_FRAGMENT_SHADER = /* glsl */ `
uniform vec3 uGridColor;
uniform float uOpacity;

varying float vEdgeFade;
varying float vDepthFade;
varying float vCenterFade;

void main() {
  float alpha = uOpacity * vEdgeFade * vDepthFade * vCenterFade;
  if (alpha <= 0.004) {
    discard;
  }

  gl_FragColor = vec4(uGridColor, alpha);
  #include <colorspace_fragment>
}
`

export const GRID_CROSS_VERTEX_SHADER = /* glsl */ `
uniform float uPixelRatio;

varying float vFade;

void main() {
  vec4 mvPosition = modelViewMatrix * vec4(position, 1.0);
  float depthFade = smoothstep(32.0, 10.0, -mvPosition.z);
  float edgeX = 1.0 - smoothstep(14.0, 22.0, abs(position.x));
  float centerDist = length(position.xz - vec2(0.0, -2.5));
  float centerFade = mix(0.35, 1.0, smoothstep(2.5, 9.0, centerDist));

  vFade = depthFade * edgeX * centerFade;
  gl_PointSize = clamp(24.0 * uPixelRatio / max(-mvPosition.z, 3.0), 1.5, 4.5 * uPixelRatio);
  gl_Position = projectionMatrix * mvPosition;
}
`

export const GRID_CROSS_FRAGMENT_SHADER = /* glsl */ `
uniform vec3 uGridColor;
uniform float uOpacity;

varying float vFade;

void main() {
  vec2 centered = gl_PointCoord - vec2(0.5);
  float dist = length(centered);
  if (dist > 0.5) {
    discard;
  }

  float radial = smoothstep(0.5, 0.1, dist);
  float alpha = uOpacity * 1.45 * radial * vFade;
  if (alpha <= 0.004) {
    discard;
  }

  gl_FragColor = vec4(uGridColor, alpha);
  #include <colorspace_fragment>
}
`

export const TRACE_VERTEX_SHADER = /* glsl */ `
attribute float aProgress;
attribute vec3 aMeta;

varying float vProgress;
varying vec3 vMeta;
varying float vDepthFade;

void main() {
  vec4 mvPosition = modelViewMatrix * vec4(position, 1.0);
  vProgress = aProgress;
  vMeta = aMeta;
  vDepthFade = smoothstep(34.0, 9.5, -mvPosition.z);
  gl_Position = projectionMatrix * mvPosition;
}
`

export const TRACE_FRAGMENT_SHADER = /* glsl */ `
uniform float uTime;
uniform vec3 uTraceBase;
uniform vec3 uTraceActive;
uniform vec3 uSignalColor;
uniform float uOpacity;

varying float vProgress;
varying vec3 vMeta;
varying float vDepthFade;

void main() {
  float head = fract(uTime * vMeta.x + vMeta.y);
  float dist = head - vProgress;
  if (dist < 0.0) {
    dist += 1.0;
  }
  // 紧跟脉冲头后的衰减尾迹
  float tail = exp(-dist * 5.8) * step(dist, 0.55);
  float signalMix = vMeta.z * tail * 0.9;

  vec3 color = mix(uTraceBase, uTraceActive, tail * 0.92);
  color = mix(color, uSignalColor, signalMix);

  float alpha = uOpacity * (0.55 + tail * 0.45) * vDepthFade;
  if (alpha <= 0.004) {
    discard;
  }

  gl_FragColor = vec4(color, alpha);
  #include <colorspace_fragment>
}
`

export const NODE_VERTEX_SHADER = /* glsl */ `
uniform float uTime;
uniform float uPixelRatio;

attribute vec3 aMeta;

varying float vTier;
varying float vPulse;
varying float vSignal;
varying float vDepthFade;

void main() {
  vec4 mvPosition = modelViewMatrix * vec4(position, 1.0);
  vTier = aMeta.x;
  vPulse = 0.5 + 0.5 * sin(uTime * 1.45 + aMeta.y * 6.28318);
  vSignal = aMeta.z;
  vDepthFade = smoothstep(34.0, 9.5, -mvPosition.z);

  float baseSize = mix(98.0, 146.0, vTier) + vPulse * 18.0;
  gl_PointSize = clamp(baseSize * uPixelRatio / max(-mvPosition.z, 3.5), 5.0 * uPixelRatio, 19.0 * uPixelRatio);
  gl_Position = projectionMatrix * mvPosition;
}
`

export const NODE_FRAGMENT_SHADER = /* glsl */ `
uniform vec3 uTraceActive;
uniform vec3 uNodeCore;
uniform vec3 uSignalColor;
uniform float uOpacity;

varying float vTier;
varying float vPulse;
varying float vSignal;
varying float vDepthFade;

void main() {
  vec2 centered = gl_PointCoord - vec2(0.5);
  float dist = length(centered);
  if (dist > 0.5) {
    discard;
  }

  float core = smoothstep(0.18, 0.06, dist);
  float ring = smoothstep(0.46, 0.39, dist) * smoothstep(0.28, 0.35, dist);
  float halo = exp(-dist * 6.5) * 0.32;

  vec3 accent = mix(uTraceActive, uSignalColor, vSignal * (0.45 + 0.45 * vPulse));
  vec3 color = mix(accent, uNodeCore, core);

  float shapeAlpha = core + ring * (0.45 + 0.25 * vPulse) + halo * (0.5 + 0.5 * vTier);
  float alpha = uOpacity * clamp(shapeAlpha, 0.0, 1.0) * vDepthFade;
  if (alpha <= 0.004) {
    discard;
  }

  gl_FragColor = vec4(color, alpha);
  #include <colorspace_fragment>
}
`

export const PULSE_VERTEX_SHADER = /* glsl */ `
uniform float uTime;
uniform float uPixelRatio;

attribute vec3 aP0;
attribute vec3 aP1;
attribute vec3 aP2;
attribute vec4 aMeta;

varying float vSignal;
varying float vLifecycle;
varying float vDepthFade;

void main() {
  float t = fract(uTime * aMeta.y + aMeta.z);
  float split = clamp(aMeta.x, 0.05, 0.95);

  vec3 pos = t < split
    ? mix(aP0, aP1, t / split)
    : mix(aP1, aP2, (t - split) / (1.0 - split));

  vec4 mvPosition = modelViewMatrix * vec4(pos, 1.0);

  vSignal = aMeta.w;
  vLifecycle = smoothstep(0.0, 0.12, t) * (1.0 - smoothstep(0.84, 1.0, t));
  vDepthFade = smoothstep(34.0, 9.5, -mvPosition.z);

  float baseSize = mix(72.0, 98.0, vSignal);
  gl_PointSize = clamp(baseSize * uPixelRatio / max(-mvPosition.z, 3.0), 3.6 * uPixelRatio, 14.0 * uPixelRatio);
  gl_Position = projectionMatrix * mvPosition;
}
`

export const PULSE_FRAGMENT_SHADER = /* glsl */ `
uniform vec3 uTraceActive;
uniform vec3 uNodeCore;
uniform vec3 uSignalColor;
uniform float uOpacity;

varying float vSignal;
varying float vLifecycle;
varying float vDepthFade;

void main() {
  vec2 centered = gl_PointCoord - vec2(0.5);
  float dist = length(centered);
  if (dist > 0.5) {
    discard;
  }

  float core = smoothstep(0.24, 0.04, dist);
  float glow = exp(-dist * 5.8) * 0.55;
  vec3 baseColor = mix(uTraceActive, uSignalColor, vSignal);
  vec3 finalColor = mix(baseColor, uNodeCore, core * (1.0 - vSignal * 0.55));

  float alpha = uOpacity * clamp(core + glow, 0.0, 1.0) * vLifecycle * vDepthFade;
  if (alpha <= 0.004) {
    discard;
  }

  gl_FragColor = vec4(finalColor, alpha);
  #include <colorspace_fragment>
}
`

import {
  BufferAttribute,
  BufferGeometry,
  Color,
  LineSegments,
  NormalBlending,
  NoToneMapping,
  PerspectiveCamera,
  Points,
  Scene,
  ShaderMaterial,
  SRGBColorSpace,
  Vector2,
  WebGLRenderer,
} from 'three'
import {
  buildSpatialGridData,
  buildTopologyGraphData,
  clampPixelRatio,
  GRID_CROSS_FRAGMENT_SHADER,
  GRID_CROSS_VERTEX_SHADER,
  GRID_FRAGMENT_SHADER,
  GRID_VERTEX_SHADER,
  NODE_FRAGMENT_SHADER,
  NODE_VERTEX_SHADER,
  PULSE_FRAGMENT_SHADER,
  PULSE_VERTEX_SHADER,
  resolveIsDarkMode,
  STATIC_POSE_TIME,
  TOPOLOGY_PALETTES,
  TRACE_FRAGMENT_SHADER,
  TRACE_VERTEX_SHADER,
  type TopologyPalette,
} from './terrain-config'

interface TerrainSceneOptions {
  onReady?: () => void
  onUnavailable?: () => void
}

interface TerrainSceneHandle {
  dispose: () => void
}

const CAMERA_BASE_X = 0
const CAMERA_BASE_Y = 4.4
const CAMERA_BASE_Z = 15.2
const CAMERA_TARGET_Y = 0.1
const CAMERA_TARGET_Z = -4.2

interface PaletteTargets {
  grid: Color
  traceBase: Color
  traceActive: Color
  nodeCore: Color
  signal: Color
  gridOpacity: number
  traceOpacity: number
  nodeOpacity: number
  pulseOpacity: number
}

function createPaletteTargets(palette: TopologyPalette): PaletteTargets {
  return {
    grid: new Color(palette.grid),
    traceBase: new Color(palette.traceBase),
    traceActive: new Color(palette.traceActive),
    nodeCore: new Color(palette.nodeCore),
    signal: new Color(palette.signal),
    gridOpacity: palette.gridOpacity,
    traceOpacity: palette.traceOpacity,
    nodeOpacity: palette.nodeOpacity,
    pulseOpacity: palette.pulseOpacity,
  }
}

function createRendererSafely(): WebGLRenderer | null {
  try {
    return new WebGLRenderer({
      antialias: true,
      alpha: true,
      powerPreference: 'low-power',
    })
  } catch {
    return null
  }
}

/**
 * 在指定容器内挂载原生 Three.js 边缘算力与视频流拓扑场景。
 * 负责 WebGL 上下文兜底、深浅主题平滑过渡、reduced-motion 降级、后台节流与完整显存回收。
 */
export function mountTerrainScene(
  container: HTMLElement,
  options: TerrainSceneOptions = {}
): TerrainSceneHandle | null {
  const renderer = createRendererSafely()
  if (!renderer) {
    options.onUnavailable?.()
    return null
  }

  let disposed = false
  let readyNotified = false
  let rafId = 0
  let elapsed = STATIC_POSE_TIME
  let lastFrameMs = 0

  const reducedMotionQuery =
    typeof window.matchMedia === 'function'
      ? window.matchMedia('(prefers-reduced-motion: reduce)')
      : null
  const colorSchemeQuery =
    typeof window.matchMedia === 'function'
      ? window.matchMedia('(prefers-color-scheme: dark)')
      : null

  let isReducedMotion = reducedMotionQuery?.matches ?? false
  let isDarkMode = resolveIsDarkMode()

  const targetPointer = new Vector2(0, 0)
  const currentPointer = new Vector2(0, 0)

  const palettes = {
    light: createPaletteTargets(TOPOLOGY_PALETTES.light),
    dark: createPaletteTargets(TOPOLOGY_PALETTES.dark),
  }

  const activePalette = isDarkMode ? palettes.dark : palettes.light
  const uniformColors = {
    grid: activePalette.grid.clone(),
    traceBase: activePalette.traceBase.clone(),
    traceActive: activePalette.traceActive.clone(),
    nodeCore: activePalette.nodeCore.clone(),
    signal: activePalette.signal.clone(),
  }

  const canvas = renderer.domElement
  canvas.setAttribute('aria-hidden', 'true')
  canvas.tabIndex = -1
  canvas.className = 'pointer-events-none block h-full w-full'

  renderer.outputColorSpace = SRGBColorSpace
  renderer.toneMapping = NoToneMapping
  renderer.setClearColor(0x000000, 0)

  const scene = new Scene()
  const initialWidth = Math.max(container.clientWidth, 1)
  const initialHeight = Math.max(container.clientHeight, 1)
  const camera = new PerspectiveCamera(
    42,
    initialWidth / initialHeight,
    0.1,
    100
  )
  camera.position.set(CAMERA_BASE_X, CAMERA_BASE_Y, CAMERA_BASE_Z)
  camera.lookAt(0, CAMERA_TARGET_Y, CAMERA_TARGET_Z)

  const initialDpr = clampPixelRatio(window.devicePixelRatio || 1)

  // 1) 稀疏透视参考网格与交点
  const gridData = buildSpatialGridData()
  const gridGeometry = new BufferGeometry()
  gridGeometry.setAttribute(
    'position',
    new BufferAttribute(gridData.positions, 3)
  )
  gridGeometry.setAttribute('aUv', new BufferAttribute(gridData.uvs, 2))

  const gridUniforms = {
    uGridColor: { value: uniformColors.grid },
    uOpacity: { value: activePalette.gridOpacity },
  }
  const gridMaterial = new ShaderMaterial({
    vertexShader: GRID_VERTEX_SHADER,
    fragmentShader: GRID_FRAGMENT_SHADER,
    uniforms: gridUniforms,
    transparent: true,
    depthWrite: false,
    blending: NormalBlending,
  })
  const gridLines = new LineSegments(gridGeometry, gridMaterial)
  gridLines.frustumCulled = false
  scene.add(gridLines)

  const gridCrossGeometry = new BufferGeometry()
  gridCrossGeometry.setAttribute(
    'position',
    new BufferAttribute(gridData.crossPositions, 3)
  )
  const gridCrossUniforms = {
    uPixelRatio: { value: initialDpr },
    uGridColor: { value: uniformColors.grid },
    uOpacity: { value: activePalette.gridOpacity },
  }
  const gridCrossMaterial = new ShaderMaterial({
    vertexShader: GRID_CROSS_VERTEX_SHADER,
    fragmentShader: GRID_CROSS_FRAGMENT_SHADER,
    uniforms: gridCrossUniforms,
    transparent: true,
    depthWrite: false,
    blending: NormalBlending,
  })
  const gridCrossPoints = new Points(gridCrossGeometry, gridCrossMaterial)
  gridCrossPoints.frustumCulled = false
  scene.add(gridCrossPoints)

  // 2) 边缘算力与视频流汇聚拓扑
  const graphData = buildTopologyGraphData()

  const traceGeometry = new BufferGeometry()
  traceGeometry.setAttribute(
    'position',
    new BufferAttribute(graphData.tracePositions, 3)
  )
  traceGeometry.setAttribute(
    'aProgress',
    new BufferAttribute(graphData.traceProgress, 1)
  )
  traceGeometry.setAttribute(
    'aMeta',
    new BufferAttribute(graphData.traceMeta, 3)
  )
  const traceUniforms = {
    uTime: { value: elapsed },
    uTraceBase: { value: uniformColors.traceBase },
    uTraceActive: { value: uniformColors.traceActive },
    uSignalColor: { value: uniformColors.signal },
    uOpacity: { value: activePalette.traceOpacity },
  }
  const traceMaterial = new ShaderMaterial({
    vertexShader: TRACE_VERTEX_SHADER,
    fragmentShader: TRACE_FRAGMENT_SHADER,
    uniforms: traceUniforms,
    transparent: true,
    depthWrite: false,
    blending: NormalBlending,
  })
  const traceLines = new LineSegments(traceGeometry, traceMaterial)
  traceLines.frustumCulled = false
  scene.add(traceLines)

  // 3) 拓扑节点（精密环形 + 内核）
  const nodeGeometry = new BufferGeometry()
  nodeGeometry.setAttribute(
    'position',
    new BufferAttribute(graphData.nodePositions, 3)
  )
  nodeGeometry.setAttribute('aMeta', new BufferAttribute(graphData.nodeMeta, 3))
  const nodeUniforms = {
    uTime: { value: elapsed },
    uPixelRatio: { value: initialDpr },
    uTraceActive: { value: uniformColors.traceActive },
    uNodeCore: { value: uniformColors.nodeCore },
    uSignalColor: { value: uniformColors.signal },
    uOpacity: { value: activePalette.nodeOpacity },
  }
  const nodeMaterial = new ShaderMaterial({
    vertexShader: NODE_VERTEX_SHADER,
    fragmentShader: NODE_FRAGMENT_SHADER,
    uniforms: nodeUniforms,
    transparent: true,
    depthWrite: false,
    blending: NormalBlending,
  })
  const nodePoints = new Points(nodeGeometry, nodeMaterial)
  nodePoints.frustumCulled = false
  scene.add(nodePoints)

  // 4) 沿折角总线流动的视频帧与推理脉冲包
  const pulseCount = graphData.pulseMeta.length / 4
  const pulseAnchorPositions = new Float32Array(pulseCount * 3)
  const pulseGeometry = new BufferGeometry()
  pulseGeometry.setAttribute(
    'position',
    new BufferAttribute(pulseAnchorPositions, 3)
  )
  pulseGeometry.setAttribute('aP0', new BufferAttribute(graphData.pulseP0, 3))
  pulseGeometry.setAttribute('aP1', new BufferAttribute(graphData.pulseP1, 3))
  pulseGeometry.setAttribute('aP2', new BufferAttribute(graphData.pulseP2, 3))
  pulseGeometry.setAttribute(
    'aMeta',
    new BufferAttribute(graphData.pulseMeta, 4)
  )
  const pulseUniforms = {
    uTime: { value: elapsed },
    uPixelRatio: { value: initialDpr },
    uTraceActive: { value: uniformColors.traceActive },
    uNodeCore: { value: uniformColors.nodeCore },
    uSignalColor: { value: uniformColors.signal },
    uOpacity: { value: activePalette.pulseOpacity },
  }
  const pulseMaterial = new ShaderMaterial({
    vertexShader: PULSE_VERTEX_SHADER,
    fragmentShader: PULSE_FRAGMENT_SHADER,
    uniforms: pulseUniforms,
    transparent: true,
    depthWrite: false,
    blending: NormalBlending,
  })
  const pulsePoints = new Points(pulseGeometry, pulseMaterial)
  pulsePoints.frustumCulled = false
  scene.add(pulsePoints)

  const syncSize = () => {
    if (disposed) {
      return
    }
    const width = Math.max(container.clientWidth, 1)
    const height = Math.max(container.clientHeight, 1)
    const aspect = width / height
    const dpr = clampPixelRatio(window.devicePixelRatio || 1)

    camera.aspect = aspect
    camera.fov = aspect < 1 ? 42 + Math.min(1, (1 - aspect) / 0.55) * 10 : 42
    camera.updateProjectionMatrix()

    renderer.setPixelRatio(dpr)
    renderer.setSize(width, height, false)

    gridCrossUniforms.uPixelRatio.value = dpr
    nodeUniforms.uPixelRatio.value = dpr
    pulseUniforms.uPixelRatio.value = dpr
  }

  const applyTargetPalette = (snap: boolean) => {
    const target = isDarkMode ? palettes.dark : palettes.light
    if (snap) {
      uniformColors.grid.copy(target.grid)
      uniformColors.traceBase.copy(target.traceBase)
      uniformColors.traceActive.copy(target.traceActive)
      uniformColors.nodeCore.copy(target.nodeCore)
      uniformColors.signal.copy(target.signal)
      gridUniforms.uOpacity.value = target.gridOpacity
      gridCrossUniforms.uOpacity.value = target.gridOpacity
      traceUniforms.uOpacity.value = target.traceOpacity
      nodeUniforms.uOpacity.value = target.nodeOpacity
      pulseUniforms.uOpacity.value = target.pulseOpacity
    }
  }

  const drawFrame = () => {
    if (disposed) {
      return
    }
    camera.position.set(
      CAMERA_BASE_X + currentPointer.x * 0.95,
      CAMERA_BASE_Y - currentPointer.y * 0.36,
      CAMERA_BASE_Z
    )
    camera.lookAt(
      currentPointer.x * 0.28,
      CAMERA_TARGET_Y - currentPointer.y * 0.16,
      CAMERA_TARGET_Z
    )

    traceUniforms.uTime.value = elapsed
    nodeUniforms.uTime.value = elapsed
    pulseUniforms.uTime.value = elapsed

    renderer.render(scene, camera)

    if (!readyNotified) {
      readyNotified = true
      options.onReady?.()
    }
  }

  const stopLoop = () => {
    if (rafId !== 0) {
      cancelAnimationFrame(rafId)
      rafId = 0
    }
  }

  const stepAnimation = (nowMs: number) => {
    if (disposed || isReducedMotion || document.hidden) {
      rafId = 0
      return
    }

    const dt =
      lastFrameMs > 0 ? Math.min((nowMs - lastFrameMs) / 1000, 0.05) : 0.016
    lastFrameMs = nowMs
    elapsed += dt

    const pointerBlend = Math.min(1, dt * 4.5)
    currentPointer.lerp(targetPointer, pointerBlend)

    const colorBlend = Math.min(1, dt * 5.5)
    const target = isDarkMode ? palettes.dark : palettes.light
    uniformColors.grid.lerp(target.grid, colorBlend)
    uniformColors.traceBase.lerp(target.traceBase, colorBlend)
    uniformColors.traceActive.lerp(target.traceActive, colorBlend)
    uniformColors.nodeCore.lerp(target.nodeCore, colorBlend)
    uniformColors.signal.lerp(target.signal, colorBlend)

    gridUniforms.uOpacity.value +=
      (target.gridOpacity - gridUniforms.uOpacity.value) * colorBlend
    gridCrossUniforms.uOpacity.value = gridUniforms.uOpacity.value
    traceUniforms.uOpacity.value +=
      (target.traceOpacity - traceUniforms.uOpacity.value) * colorBlend
    nodeUniforms.uOpacity.value +=
      (target.nodeOpacity - nodeUniforms.uOpacity.value) * colorBlend
    pulseUniforms.uOpacity.value +=
      (target.pulseOpacity - pulseUniforms.uOpacity.value) * colorBlend

    drawFrame()
    rafId = requestAnimationFrame(stepAnimation)
  }

  const startLoop = () => {
    if (disposed || isReducedMotion || document.hidden || rafId !== 0) {
      return
    }
    lastFrameMs = 0
    rafId = requestAnimationFrame(stepAnimation)
  }

  const onPointerMove = (event: PointerEvent) => {
    if (isReducedMotion) {
      return
    }
    const width = Math.max(window.innerWidth, 1)
    const height = Math.max(window.innerHeight, 1)
    targetPointer.set(
      (event.clientX / width) * 2 - 1,
      -(event.clientY / height) * 2 + 1
    )
  }

  const onPointerLeave = () => {
    targetPointer.set(0, 0)
  }

  const onThemeChange = () => {
    const nextDark = resolveIsDarkMode()
    if (nextDark === isDarkMode) {
      return
    }
    isDarkMode = nextDark
    if (isReducedMotion) {
      applyTargetPalette(true)
      drawFrame()
    }
  }

  const onReducedMotionChange = (event: MediaQueryListEvent) => {
    isReducedMotion = event.matches
    if (isReducedMotion) {
      stopLoop()
      currentPointer.set(0, 0)
      targetPointer.set(0, 0)
      applyTargetPalette(true)
      drawFrame()
    } else {
      startLoop()
    }
  }

  const onVisibilityChange = () => {
    if (document.hidden) {
      stopLoop()
    } else if (!isReducedMotion) {
      startLoop()
    }
  }

  const onContextLost = (event: Event) => {
    event.preventDefault()
    stopLoop()
    options.onUnavailable?.()
  }

  container.appendChild(canvas)
  syncSize()
  applyTargetPalette(true)

  let resizeObserver: ResizeObserver | null = null
  if (typeof ResizeObserver === 'function') {
    resizeObserver = new ResizeObserver(() => {
      syncSize()
      if (isReducedMotion) {
        drawFrame()
      }
    })
    resizeObserver.observe(container)
  }

  const onWindowResize = () => {
    syncSize()
    if (isReducedMotion) {
      drawFrame()
    }
  }

  const themeObserver =
    typeof MutationObserver === 'function'
      ? new MutationObserver(onThemeChange)
      : null
  themeObserver?.observe(document.documentElement, {
    attributes: true,
    attributeFilter: ['class'],
  })

  window.addEventListener('resize', onWindowResize)
  window.addEventListener('pointermove', onPointerMove, { passive: true })
  document.documentElement.addEventListener('pointerleave', onPointerLeave)
  document.addEventListener('visibilitychange', onVisibilityChange)
  canvas.addEventListener('webglcontextlost', onContextLost)
  reducedMotionQuery?.addEventListener('change', onReducedMotionChange)
  colorSchemeQuery?.addEventListener('change', onThemeChange)

  // 首帧立即绘制，避免等待第一拍 rAF 造成的视觉空档
  drawFrame()
  if (!isReducedMotion) {
    startLoop()
  }

  return {
    dispose: () => {
      if (disposed) {
        return
      }
      disposed = true
      stopLoop()

      resizeObserver?.disconnect()
      themeObserver?.disconnect()
      window.removeEventListener('resize', onWindowResize)
      window.removeEventListener('pointermove', onPointerMove)
      document.documentElement.removeEventListener(
        'pointerleave',
        onPointerLeave
      )
      document.removeEventListener('visibilitychange', onVisibilityChange)
      canvas.removeEventListener('webglcontextlost', onContextLost)
      reducedMotionQuery?.removeEventListener('change', onReducedMotionChange)
      colorSchemeQuery?.removeEventListener('change', onThemeChange)

      gridGeometry.dispose()
      gridMaterial.dispose()
      gridCrossGeometry.dispose()
      gridCrossMaterial.dispose()
      traceGeometry.dispose()
      traceMaterial.dispose()
      nodeGeometry.dispose()
      nodeMaterial.dispose()
      pulseGeometry.dispose()
      pulseMaterial.dispose()
      renderer.dispose()

      if (canvas.parentElement === container) {
        container.removeChild(canvas)
      }
    },
  }
}

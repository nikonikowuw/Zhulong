import globals from 'globals'
import js from '@eslint/js'
import pluginQuery from '@tanstack/eslint-plugin-query'
import reactHooks from 'eslint-plugin-react-hooks'
import reactRefresh from 'eslint-plugin-react-refresh'
import { defineConfig } from 'eslint/config'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import tseslint from 'typescript-eslint'

const configDir = path.dirname(fileURLToPath(import.meta.url))
const featuresDir = path.join(configDir, 'src/features')
const featureNames = fs
  .readdirSync(featuresDir, { withFileTypes: true })
  .filter((entry) => entry.isDirectory())
  .map((entry) => entry.name)
  .sort()

const listPageEntries = [
  'src/features/persons/index.tsx',
  'src/features/cameras/index.tsx',
  'src/features/algorithms/index.tsx',
  'src/features/audit/index.tsx',
  'src/features/tasks/index.tsx',
]

function crossFeaturePattern(featureName) {
  return {
    regex: `^@/features/(?!${featureName}(?:/|$))[^/]+/(?!contract$|index$).+`,
    message:
      '跨特性导入只能走对方的公共入口（@/features/<name> 或 @/features/<name>/contract），禁止深层导入内部文件。',
  }
}

const listPageHeaderMainPaths = [
  {
    name: '@/components/layout/header',
    message:
      '列表页请用 @/components/list-page 的 ListPage，不要直接渲染 Header。',
  },
  {
    name: '@/components/layout/main',
    message:
      '列表页请用 @/components/list-page 的 ListPage，不要直接渲染 Main。',
  },
]

const crossFeatureBoundaryConfigs = featureNames.map((featureName) => ({
  files: [`src/features/${featureName}/**/*.{ts,tsx}`],
  ignores: listPageEntries,
  rules: {
    'no-restricted-imports': [
      'error',
      {
        patterns: [crossFeaturePattern(featureName)],
      },
    ],
  },
}))

const listPageBoundaryConfigs = listPageEntries.map((entryFile) => {
  const featureName = entryFile.split('/')[2]
  return {
    files: [entryFile],
    rules: {
      'no-restricted-imports': [
        'error',
        {
          paths: listPageHeaderMainPaths,
          patterns: [crossFeaturePattern(featureName)],
        },
      ],
    },
  }
})

export default defineConfig(
  { ignores: ['dist', '.vite', 'src/components/ui', 'public'] },
  {
    extends: [
      js.configs.recommended,
      ...tseslint.configs.recommended,
      ...pluginQuery.configs['flat/recommended'],
    ],
    files: ['**/*.{ts,tsx}'],
    languageOptions: {
      ecmaVersion: 2020,
      globals: globals.browser,
    },
    plugins: {
      'react-hooks': reactHooks,
      'react-refresh': reactRefresh,
    },
    rules: {
      ...reactHooks.configs.recommended.rules,
      'react-refresh/only-export-components': [
        'warn',
        { allowConstantExport: true },
      ],
      'no-console': 'error',
      'no-unused-vars': 'off',
      '@typescript-eslint/no-unused-vars': [
        'error',
        {
          args: 'all',
          argsIgnorePattern: '^_',
          caughtErrors: 'all',
          caughtErrorsIgnorePattern: '^_',
          destructuredArrayIgnorePattern: '^_',
          varsIgnorePattern: '^_',
          ignoreRestSiblings: true,
        },
      ],
      // Enforce type-only imports for TypeScript types
      '@typescript-eslint/consistent-type-imports': [
        'error',
        {
          prefer: 'type-imports',
          fixStyle: 'inline-type-imports',
          disallowTypeAnnotations: false,
        },
      ],
      // Prevent duplicate imports from the same module
      'no-duplicate-imports': 'error',
    },
  },
  ...crossFeatureBoundaryConfigs,
  ...listPageBoundaryConfigs,
  {
    // 共享层不得反向依赖业务特性。现有 3 处历史例外显式列在 ignores 中，
    // 任何新增的反向导入都会立即报错；src/lib/i18n.ts 仅聚合静态 locale JSON。
    files: [
      'src/components/**/*.{ts,tsx}',
      'src/hooks/**/*.{ts,tsx}',
      'src/context/**/*.{ts,tsx}',
      'src/stores/**/*.{ts,tsx}',
      'src/lib/**/*.{ts,tsx}',
    ],
    ignores: [
      '**/*.test.{ts,tsx}',
      'src/lib/i18n.ts',
      'src/components/sign-out-dialog.tsx',
      'src/components/layout/authenticated-layout.tsx',
      'src/stores/auth-store.ts',
    ],
    rules: {
      'no-restricted-imports': [
        'error',
        {
          patterns: [
            {
              group: ['@/features', '@/features/**'],
              message:
                '共享层（components/hooks/context/stores/lib）不得反向导入 @/features/*。',
            },
          ],
        },
      ],
    },
  }
)

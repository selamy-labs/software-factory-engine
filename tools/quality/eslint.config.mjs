import path from "node:path";
import tsPlugin from "@typescript-eslint/eslint-plugin";
import tsParser from "@typescript-eslint/parser";
import vitestPlugin from "@vitest/eslint-plugin";

export function createConfig(tsconfigPath, tsconfigRootDir) {
  return [
    {
      ignores: [
        "**/node_modules/**",
        "**/bazel-*/**",
        "**/dist/**",
        "**/*.d.ts",
        "proto/**",
      ],
    },
    {
      files: ["**/*.ts", "**/*.tsx"],
      languageOptions: {
        parser: tsParser,
        parserOptions: {
          project: tsconfigPath,
          tsconfigRootDir,
        },
      },
      plugins: {
        "@typescript-eslint": tsPlugin,
      },
      rules: {
        complexity: ["error", { max: 10 }],
        "max-depth": ["error", { max: 3 }],
        "no-else-return": "error",
        "@typescript-eslint/switch-exhaustiveness-check": "error",
      },
    },
    {
      files: ["**/*.test.ts", "**/*.test.tsx", "**/*.spec.ts", "**/*.spec.tsx"],
      plugins: {
        vitest: vitestPlugin,
      },
      rules: {
        "vitest/max-expects": ["error", { max: 1 }],
        "vitest/no-focused-tests": "error",
        "vitest/no-disabled-tests": "error",
        "vitest/no-identical-title": "error",
      },
    },
  ];
}

const defaultRoot = import.meta.dirname;
const defaultTsconfig =
  process.env.ESLINT_TSCONFIG_PATH ||
  path.join(defaultRoot, "tsconfig.eslint.json");

export default createConfig(defaultTsconfig, path.dirname(defaultTsconfig));

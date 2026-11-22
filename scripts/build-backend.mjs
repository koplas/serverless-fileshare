import { mkdir } from 'node:fs/promises';
import { spawnSync } from 'node:child_process';
import { resolve } from 'node:path';

await mkdir('build/lambda', { recursive: true });
const result = spawnSync('go', [
  'build', '-tags', 'lambda.norpc', '-trimpath', '-ldflags=-s -w',
  '-o', resolve('build/lambda/bootstrap'), './cmd/fileshare',
], {
  cwd: 'backend',
  env: { ...process.env, GOOS: 'linux', GOARCH: 'arm64', CGO_ENABLED: '0' },
  stdio: 'inherit',
});
if (result.error) throw result.error;
process.exitCode = result.status ?? 1;

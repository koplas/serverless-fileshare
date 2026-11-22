import { build } from 'esbuild';
import { mkdir, copyFile } from 'node:fs/promises';

await mkdir('web/dist', { recursive: true });
await build({
  entryPoints: ['web/src/app.ts'],
  outfile: 'web/dist/app.js',
  bundle: true,
  format: 'esm',
  target: ['es2022'],
  minify: true,
  sourcemap: false,
  legalComments: 'none',
});
await Promise.all(['index.html', 'style.css'].map(name => copyFile(`web/${name}`, `web/dist/${name}`)));

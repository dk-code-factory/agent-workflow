import { resolve } from 'node:path';
import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

// Bundle the existing fixtures once while retaining React development/StrictMode
// checks. Local UF verification continues to use the build-free dev server.
export default defineConfig({
  plugins: [react()],
  resolve: { dedupe: ['react', 'react-dom'] },
  define: { 'process.env.NODE_ENV': JSON.stringify('development') },
  build: {
    outDir: '.browser-artifacts',
    emptyOutDir: true,
    rolldownOptions: {
      input: {
        playground: resolve(import.meta.dirname, 'index.html'),
        embedding: resolve(import.meta.dirname, 'test/browser.html'),
        nativeRuntime: resolve(import.meta.dirname, 'test/native-runtime-react.html'),
      },
    },
  },
});

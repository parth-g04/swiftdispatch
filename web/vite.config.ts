import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

// In development the map talks to the gateway (nginx in docker-compose) on :8080.
// Override with VITE_API_TARGET=http://localhost:8085 to hit ops-gateway directly.
const target = process.env.VITE_API_TARGET ?? 'http://localhost:8080';

export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: {
      '/v1': { target, changeOrigin: true, ws: true },
    },
  },
  build: { outDir: 'dist', sourcemap: false, chunkSizeWarningLimit: 2500 },
});

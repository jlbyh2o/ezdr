import path from 'node:path'
import tailwindcss from '@tailwindcss/vite'
import react from '@vitejs/plugin-react'
import { defineConfig } from 'vite'

// https://vite.dev/config/
export default defineConfig({
  plugins: [react(), tailwindcss()],
  resolve: {
    alias: {
      '@': path.resolve(import.meta.dirname, './src'),
    },
  },
  build: {
    // A single bundle is fine for an admin portal (about 170 kB gzipped).
    chunkSizeWarningLimit: 800,
  },
  server: {
    // During development, forward API calls to the development portal
    // (go run ./cmd/ezdr-devportal). The Host header stays the dev server's,
    // so the portal's same-origin check passes. PORT and DEVPORTAL_PORT
    // override the default ports.
    port: Number(process.env.PORT) || 5173,
    proxy: {
      '^/(ezdr\\.|dev/|api/)': {
        target: `http://127.0.0.1:${process.env.DEVPORTAL_PORT || 8080}`,
        changeOrigin: false,
      },
    },
  },
})

import {defineConfig} from 'vite';import vue from '@vitejs/plugin-vue';
export default defineConfig({plugins:[vue()],base:'./',
build:{outDir:'../frontend/dist',emptyOutDir:true,assetsInlineLimit:100000000,chunkSizeWarningLimit:2000}});

import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

export default defineConfig(({ command, isPreview }) => {
  // Production uses the same-origin API embedded in the CLI. Only the
  // development server needs a proxy to the workspace's running dashboard.
  const target = process.env.CODEFLY_CLI_SERVER;
  if (command === "serve" && !isPreview && !target) {
    throw new Error("Set CODEFLY_CLI_SERVER to the dashboard URL printed by codefly server.");
  }
  return {
    plugins: [react()],
    build: {
      outDir: "../../pkg/web/go-grpc/out",
      emptyOutDir: true,
    },
    server: {
      proxy: target ? {
        "/codefly.cli.v1.CLI": { target, changeOrigin: true },
      } : undefined,
    },
  };
});

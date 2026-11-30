import { bindings, defineConfig, defineWorker } from "cf/config";

export default defineConfig({
  worker: defineWorker({
    name: "zcrypt-web",
    entrypoint: "vinext/server/fetch-handler",
    compatibilityDate: "2026-11-20",
    compatibilityFlags: ["nodejs_compat"],
    // Free plan: 200k log events a day. Each sampled request writes several,
    // so sample 10% to stay inside it under load.
    observability: {
      enabled: true,
      headSamplingRate: 0.1,
      logs: { enabled: true, invocationLogs: true, headSamplingRate: 0.1 },
      traces: { enabled: true, headSamplingRate: 0.1 },
    },
    assets: {
      htmlHandling: "none",
      notFoundHandling: "none",
      // Files in public/ skip the Worker: static asset requests are free and
      // don't count toward the 100k Worker requests a day.
      runWorkerFirst: [
        "/*",
        "!/_next/static/*",
        "!/*/_next/static/*",
        "!/favicon.svg",
        "!/favicon.ico",
        "!/apple-touch-icon.png",
        "!/og/*",
        "!/brand/*",
        "!/fonts/*",
        "!/wosmo-*",
        "!/sql-wasm.wasm",
        "!/install.sh",
        "!/install.ps1",
      ],
    },
    env: {
      ASSETS: bindings.assets(),
      VINEXT_KV_CACHE: bindings.kv(),
      // Set with the Cloudflare dashboard or CLI, never in the repo. Locally,
      // put them in app/frontend/.dev.vars (gitignored).
      ZCRYPT_PROXY_SECRET: bindings.secret(),
    },
  }),
});

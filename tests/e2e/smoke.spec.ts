import {
  test,
  expect,
  request,
  type Browser,
  type BrowserContext,
  type ConsoleMessage,
  type Page,
} from "@playwright/test";
import { execFileSync } from "child_process";
import { createHash, randomBytes } from "crypto";
import fs from "fs";
import { loginUser, registerUser, skipTourIfShown, testEmail, testUsername } from "./helpers";

// End-to-end smoke of the core product on the isolated stack. Storage is an
// in-memory mock platform that the backend exposes only in an integration-tagged
// build running with DEV_MODE=true (POST /api/dev/mock-storage). Against any other
// backend the whole suite skips.

const API_URL = process.env.E2E_API_URL || "http://localhost:8080";
const PASSWORD = process.env.E2E_PASSWORD || `Sm0ke-${randomBytes(9).toString("hex")}!`;
const PASSPHRASE = "smoke-passphrase-2026";
const TTFR_BUDGET_MS = 15_000;
const DB_URL = process.env.E2E_DATABASE_URL || "postgres://zcrypt:testpassword@127.0.0.1:5434/zcrypt_test";
const PSQL = process.env.E2E_PSQL || "/Applications/Postgres.app/Contents/Versions/latest/bin/psql";

const sha256 = (b: Buffer | Uint8Array) => createHash("sha256").update(b).digest("hex");

interface SmokeFile {
  name: string;
  bytes: Buffer;
}

const single: SmokeFile = { name: "smoke-report.bin", bytes: randomBytes(96 * 1024) };
const folderName = "Smoke Folder";
const dragFolder = "Drag Target";
const dragFiles: SmokeFile[] = [
  { name: "drag-one.bin", bytes: randomBytes(8 * 1024) },
  { name: "drag-two.bin", bytes: randomBytes(8 * 1024) },
  { name: "drag-three.bin", bytes: randomBytes(8 * 1024) },
];
const folderFiles: SmokeFile[] = [
  { name: "alpha-notes.bin", bytes: randomBytes(24 * 1024) },
  { name: "beta-data.bin", bytes: randomBytes(40 * 1024) },
];

// Entry names from a zip's central directory (enough to check names without a dependency).
function zipEntryNames(zip: Buffer): string[] {
  let eocd = -1;
  for (let i = zip.length - 22; i >= 0; i--) {
    if (zip.readUInt32LE(i) === 0x06054b50) {
      eocd = i;
      break;
    }
  }
  if (eocd < 0) throw new Error("not a zip: no end-of-central-directory record");
  const count = zip.readUInt16LE(eocd + 10);
  let off = zip.readUInt32LE(eocd + 16);
  const names: string[] = [];
  for (let n = 0; n < count; n++) {
    if (zip.readUInt32LE(off) !== 0x02014b50) throw new Error("bad central directory entry");
    const nameLen = zip.readUInt16LE(off + 28);
    const extraLen = zip.readUInt16LE(off + 30);
    const commentLen = zip.readUInt16LE(off + 32);
    names.push(zip.subarray(off + 46, off + 46 + nameLen).toString("utf8"));
    off += 46 + nameLen + extraLen + commentLen;
  }
  return names;
}

async function downloadBytes(p: Page, trigger: () => Promise<void>) {
  const [dl] = await Promise.all([p.waitForEvent("download"), trigger()]);
  const path = await dl.path();
  return { name: dl.suggestedFilename(), bytes: fs.readFileSync(path) };
}

function promoteToAdmin(adminEmail: string): boolean {
  try {
    execFileSync(PSQL, [DB_URL, "-qc", `UPDATE users SET role='admin' WHERE email='${adminEmail}'`], { stdio: "ignore" });
    return true;
  } catch {
    return false;
  }
}

async function freshContext(browser: Browser): Promise<BrowserContext> {
  return browser.newContext({ acceptDownloads: true });
}

// Upload through the real UI. The first upload also unlocks the vault and
// confirms the one-time passphrase warning.
async function uploadViaUI(page: Page, files: SmokeFile[]) {
  await page.getByRole("button", { name: "Upload", exact: true }).click();
  await page
    .locator('input[type="file"]')
    .first()
    .setInputFiles(files.map((f) => ({ name: f.name, mimeType: "application/octet-stream", buffer: f.bytes })));

  const unlock = page.getByPlaceholder("Your encryption passphrase");
  if (await unlock.isVisible({ timeout: 3_000 }).catch(() => false)) {
    await unlock.fill(PASSPHRASE);
    await page.getByRole("button", { name: "Unlock", exact: true }).click();
  }
  const confirm = page.getByPlaceholder("Type it again");
  const done = page.getByText(/^Saved to /).or(page.getByRole("button", { name: "Clear done" })).first();
  await expect(confirm.or(done)).toBeVisible({ timeout: 30_000 });
  if (await confirm.isVisible()) {
    await confirm.fill(PASSPHRASE);
    await page.getByRole("checkbox", { name: /I understand my passphrase/ }).click();
    await page.getByRole("button", { name: "I understand, continue" }).click();
  }

  await expect(done).toBeVisible({ timeout: 30_000 });
  const clear = page.getByRole("button", { name: "Clear done" });
  if (await clear.isVisible().catch(() => false)) await clear.click();
  for (const f of files) {
    await expect(page.getByText(f.name, { exact: true }).first()).toBeVisible();
  }
}

// A new admin is told about open reports a moment after the app opens; tests
// about something else close that dialog first.
async function dismissReportAlert(p: Page) {
  const later = p.getByRole("button", { name: "Later" });
  try {
    await later.waitFor({ state: "visible", timeout: 6_000 });
    await later.click();
    await later.waitFor({ state: "hidden" });
  } catch {
    return;
  }
}

async function adminPage(browser: Browser, keepReportAlert = false): Promise<Page | null> {
  const adminEmail = testEmail("smoke-admin");
  const ctx = await freshContext(browser);
  const p = await ctx.newPage();
  const reg = await p.request.post(`${API_URL}/api/auth/register`, {
    data: { email: adminEmail, password: PASSWORD, username: testUsername("smokeadmin") },
  });
  expect(reg.ok(), `admin register: ${reg.status()}`).toBeTruthy();
  if (!promoteToAdmin(adminEmail)) {
    await ctx.close();
    return null;
  }
  await loginUser(p, adminEmail, PASSWORD);
  if (!keepReportAlert) await dismissReportAlert(p);
  return p;
}

test.describe.configure({ mode: "serial" });

test.describe("Smoke: vault, sharing, tools, session", () => {
  let page: Page;
  let email: string;
  const cspViolations: string[] = [];

  test.beforeAll(async ({ browser }) => {
    const probe = await request.newContext();
    const res = await probe.post(`${API_URL}/api/dev/mock-storage`);
    await probe.dispose();
    // 401 means the route exists (auth required); 404/405 means a build without it.
    // CI always starts that build, so there a missing route is a failure, not a skip.
    if (process.env.CI) expect(res.status(), "backend has no mock storage").toBe(401);
    test.skip(res.status() !== 401, "backend has no mock storage (needs -tags=integration and DEV_MODE=true)");

    const context = await browser.newContext({ acceptDownloads: true });
    await context.addInitScript(() => localStorage.setItem("zcrypt-remember-device", "1"));
    page = await context.newPage();
    const recordCsp = (msg: ConsoleMessage) => {
      if (msg.type() === "error" && msg.text().includes("Content Security Policy")) {
        cspViolations.push(msg.text().slice(0, 300));
      }
    };
    page.on("console", recordCsp);
    email = testEmail("smoke");
  });

  test.afterAll(async () => {
    await page?.context().close();
  });

  test("register, skip onboarding, empty vault loads", async () => {
    await registerUser(page, email, PASSWORD);

    const api = await request.newContext();
    const login = await api.post(`${API_URL}/api/auth/login`, { data: { email, password: PASSWORD } });
    expect(login.ok()).toBeTruthy();
    const { access_token } = await login.json();
    const auth = { headers: { Authorization: `Bearer ${access_token}` } };
    expect((await api.post(`${API_URL}/api/dev/mock-storage`, auth)).ok()).toBeTruthy();
    expect((await api.post(`${API_URL}/api/dev/mock-global-storage`, auth)).ok()).toBeTruthy();
    await api.dispose();

    await loginUser(page, email, PASSWORD);
    await expect(page.getByText("Nothing to hide yet")).toBeVisible({ timeout: 15_000 });
  });

  test("vault tour appears once, can be skipped and does not come back", async () => {
    await page.evaluate(() => {
      Object.keys(localStorage)
        .filter((k) => k.startsWith("zcrypt-tours:"))
        .forEach((k) => localStorage.removeItem(k));
    });
    await page.goto("/dashboard");
    const skip = page.getByRole("button", { name: "Skip tour" });
    await expect(skip).toBeVisible({ timeout: 15_000 });
    await skip.click();
    await expect(skip).toBeHidden();

    await page.reload();
    await expect(page.getByText("Nothing to hide yet").or(page.getByText(single.name, { exact: true }).first())).toBeVisible({
      timeout: 15_000,
    });
    await page.waitForTimeout(2_500);
    await expect(skip).toHaveCount(0);
  });

  test("upload a small file and it appears", async () => {
    await uploadViaUI(page, [single]);
  });

  test("vault time-to-first-row on reload", async () => {
    const started = Date.now();
    await page.goto("/dashboard");
    await expect(page.getByText(single.name, { exact: true }).first()).toBeVisible({ timeout: TTFR_BUDGET_MS });
    const ttfr = Date.now() - started;
    test.info().annotations.push({ type: "ttfr_ms", description: String(ttfr) });
    expect(ttfr).toBeLessThan(TTFR_BUDGET_MS);
  });

  test("dragging files onto a folder moves every one, not just the first", async () => {
    await page.goto("/dashboard");
    await page.getByRole("button", { name: "New folder" }).first().click();
    await page.getByPlaceholder("Folder name").fill(dragFolder);
    await page.getByRole("button", { name: "Create", exact: true }).click();
    const folder = page.getByText(dragFolder, { exact: true }).first();
    await expect(folder).toBeVisible();
    await uploadViaUI(page, dragFiles);

    // Native drag and drop. A drag that a slow runner drops before the folder
    // registers it is tried again; the check is that the file left the root.
    for (const f of dragFiles) {
      const item = page.getByText(f.name, { exact: true });
      await expect(async () => {
        if (await item.count()) await item.first().dragTo(folder);
        await expect(item).toHaveCount(0, { timeout: 3_000 });
      }).toPass({ timeout: 30_000 });
    }

    await folder.click();
    for (const f of dragFiles) {
      await expect(page.getByText(f.name, { exact: true }).first()).toBeVisible({ timeout: 10_000 });
    }
    await page.goto("/dashboard");
  });

  test("file share: fresh browser downloads the original name and bytes", async ({ browser }) => {
    await page.getByText(single.name, { exact: true }).first().click({ button: "right" });
    await page.getByRole("menuitem", { name: "Share" }).click();
    await skipTourIfShown(page);
    await page.getByRole("button", { name: "Generate Link" }).click();
    const url = await page.locator('input[readonly][value*="/s/"]').inputValue();
    expect(url).toContain("#key=");
    await page.goto("/dashboard");

    const ctx = await freshContext(browser);
    try {
      const guest = await ctx.newPage();
      await guest.goto(url);
      await expect(guest.getByText(single.name, { exact: true })).toBeVisible({ timeout: 15_000 });
      const got = await downloadBytes(guest, () =>
        guest.getByRole("button", { name: /Download/ }).first().click(),
      );
      expect(got.name).toBe(single.name);
      expect(sha256(got.bytes)).toBe(sha256(single.bytes));
    } finally {
      await ctx.close();
    }
  });

  test("folder share: zip entries keep their real names", async ({ browser }) => {
    await page.getByRole("button", { name: "New folder" }).first().click();
    await page.getByPlaceholder("Folder name").fill(folderName);
    await page.getByRole("button", { name: "Create", exact: true }).click();
    await page.getByText(folderName, { exact: true }).first().click();
    await expect(page.getByText(single.name, { exact: true })).toHaveCount(0);
    await uploadViaUI(page, folderFiles);

    await page.goto("/dashboard");
    await page.getByText(folderName, { exact: true }).first().click({ button: "right" });
    await page.getByRole("menuitem", { name: "Share" }).click();
    await expect(page.getByText(`${folderFiles.length} files will be shared`)).toBeVisible({ timeout: 15_000 });
    await page.getByRole("button", { name: "Create link" }).click();
    const url = await page.locator('input[readonly][value*="/f/"]').inputValue();
    expect(url).toContain("#");
    await page.goto("/dashboard");

    const ctx = await freshContext(browser);
    try {
      const guest = await ctx.newPage();
      await guest.goto(url);
      for (const f of folderFiles) {
        await expect(guest.getByText(f.name, { exact: true }).first()).toBeVisible({ timeout: 15_000 });
      }
      const got = await downloadBytes(guest, () =>
        guest.getByRole("button", { name: /Download all/ }).click(),
      );
      expect(got.name).toMatch(/\.zip$/);
      const entries = zipEntryNames(got.bytes).map((n) => n.split("/").pop());
      expect(entries.sort()).toEqual(folderFiles.map((f) => f.name).sort());
    } finally {
      await ctx.close();
    }
  });

  test("insights second visit issues no analytics request", async () => {
    // The app holds an SSE stream open, so "networkidle" never settles; wait on
    // the analytics responses themselves instead.
    const firstLoad = page.waitForResponse((r) => r.url().includes("/api/analytics/"));
    await page.getByRole("link", { name: "Insights" }).first().click();
    await page.waitForURL(/\/analytics/);
    await firstLoad;
    await page.waitForTimeout(1_500);

    await page.getByRole("link", { name: "Vault" }).first().click();
    await page.waitForURL(/\/dashboard/);
    await expect(page.getByText(folderName, { exact: true }).first()).toBeVisible();

    const hits: string[] = [];
    const onRequest = (r: { url(): string }) => {
      if (r.url().includes("/api/analytics/")) hits.push(r.url());
    };
    page.on("request", onRequest);
    await page.getByRole("link", { name: "Insights" }).first().click();
    await page.waitForURL(/\/analytics/);
    await page.waitForTimeout(2_500);
    page.off("request", onRequest);
    expect(hits).toEqual([]);
  });

  test("pad round-trip", async ({ browser }) => {
    const secret = `smoke pad ${Date.now()}\nline two`;
    const ctx = await freshContext(browser);
    try {
      const author = await ctx.newPage();
      await author.goto("/pad");
      await author.getByPlaceholder("Type or paste your text here...").fill(secret);
      await author.getByRole("button", { name: /Encrypt & Share/ }).click();
      const link = (await author.getByText(/\/pad\/[^\s]+#/).first().textContent())?.trim() ?? "";
      expect(link).toContain("/pad/");

      const readerCtx = await freshContext(browser);
      try {
        const reader = await readerCtx.newPage();
        await reader.goto(link);
        await reader.getByRole("button", { name: /Decrypt & View/ }).click();
        await expect(reader.locator("pre")).toHaveText(secret);
      } finally {
        await readerCtx.close();
      }
    } finally {
      await ctx.close();
    }
  });

  test("send round-trip", async ({ browser }) => {
    const file: SmokeFile = { name: "smoke-send.bin", bytes: randomBytes(64 * 1024) };
    const ctx = await freshContext(browser);
    try {
      const sender = await ctx.newPage();
      await sender.goto("/send");
      await sender
        .locator('input[type="file"]')
        .first()
        .setInputFiles({ name: file.name, mimeType: "application/octet-stream", buffer: file.bytes });
      await sender.getByRole("button", { name: /Encrypt & Send/ }).click();
      const linkText = sender.getByText(/\/send\/[^\s]+#/).first();
      await expect(linkText.or(sender.getByText("Upload Failed"))).toBeVisible({ timeout: 20_000 });
      expect(await sender.getByText("Upload Failed").isVisible(), await sender.locator("body").innerText()).toBe(false);
      const link = (await linkText.textContent())?.trim() ?? "";
      expect(link).toContain("/send/");

      const recvCtx = await freshContext(browser);
      try {
        const recv = await recvCtx.newPage();
        await recv.goto(link);
        await expect(recv.getByText(file.name, { exact: true }).first()).toBeVisible({ timeout: 15_000 });
        const got = await downloadBytes(recv, () =>
          recv.getByRole("button", { name: /Download/ }).first().click(),
        );
        expect(got.name).toBe(file.name);
        expect(sha256(got.bytes)).toBe(sha256(file.bytes));
      } finally {
        await recvCtx.close();
      }
    } finally {
      await ctx.close();
    }
  });

  test("a bug report alerts the admin on opening the app, and the admin's reply reaches the reporter", async ({ browser }) => {
    const description = `smoke bug ${Date.now()}: the widget misbehaves`;
    const reply = `smoke reply ${Date.now()}: fixed in the next update`;
    await page.goto("/dashboard");
    await page.getByRole("button", { name: "Account menu" }).click();
    await page.getByRole("button", { name: "Report a bug" }).click();
    await page.getByLabel("Bug description").fill(description);
    await page.getByRole("button", { name: "Send report" }).click();
    await expect(page.getByText("Bug report sent. Thank you.").first()).toBeVisible({ timeout: 10_000 });

    const admin = await adminPage(browser, true);
    if (process.env.CI) expect(admin, "psql could not promote an admin").not.toBeNull();
    if (!admin) test.skip(true, "cannot promote an admin (psql unavailable)");
    try {
      // The pop-up waits for the first-time tour, then shows.
      await skipTourIfShown(admin!);
      const alert = admin!.getByRole("dialog").filter({ hasText: "new report" });
      await expect(alert).toBeVisible({ timeout: 15_000 });
      await expect(alert.getByText(description)).toBeVisible();

      // The same news in the notification bell.
      await alert.getByRole("button", { name: "Later" }).click();
      await expect(alert).toBeHidden();
      await admin!.getByRole("button", { name: /unread notification/ }).click();
      await admin!.getByText(/new report/).first().click();
      await expect(admin!).toHaveURL(/\/admin\/reports/);

      // Told once: it does not come back on the next open.
      await admin!.reload();
      await expect(admin!.getByText(description).first()).toBeVisible({ timeout: 15_000 });
      await admin!.goto("/dashboard");
      await admin!.waitForTimeout(4_500);
      await expect(admin!.getByRole("dialog").filter({ hasText: "new report" })).toHaveCount(0);

      await admin!.goto("/admin/reports");
      await admin!.getByText(description).first().click();
      await admin!.getByLabel("Reply to the reporter").fill(reply);
      await admin!.getByRole("button", { name: "Send reply" }).click();
      await expect(admin!.getByText(/Reply sent/).first()).toBeVisible({ timeout: 10_000 });
    } finally {
      await admin!.context().close();
    }

    // The reporter's open app shows the reply without a reload.
    const answer = page.getByRole("dialog").filter({ hasText: "We replied to your report" });
    await expect(answer).toBeVisible({ timeout: 20_000 });
    await expect(answer.getByText(description)).toBeVisible();
    await expect(answer.getByText(reply)).toBeVisible();
    await answer.getByRole("button", { name: "Got it" }).click();
    await expect(answer).toBeHidden();

    // Read once: it stays closed after a reload.
    await page.reload();
    await page.waitForTimeout(4_500);
    await expect(page.getByRole("dialog").filter({ hasText: "We replied to your report" })).toHaveCount(0);
  });

  test("review is moderated and then served publicly", async ({ browser }) => {
    const quote = `smoke review ${Date.now()}: honest and quick`;
    const api = await request.newContext();
    const before = await (await api.get(`${API_URL}/api/reviews/public`)).json();
    expect(JSON.stringify(before)).not.toContain(quote);

    await page.goto("/dashboard");
    await page.getByRole("button", { name: "Account menu" }).click();
    await page.getByRole("button", { name: "Rate zcrypt" }).click();
    await page.getByRole("radio", { name: "5 stars" }).click();
    await page.getByLabel("Your review").fill(quote);
    await page.getByLabel("Display name").fill("Smoke Tester");
    await page.getByText("OK to show on the website").click();
    await page.getByRole("button", { name: "Send review" }).click();
    await expect(page.getByText(/Thanks\. It will show on the site/).first()).toBeVisible({ timeout: 10_000 });

    const pending = await (await api.get(`${API_URL}/api/reviews/public`)).json();
    expect(JSON.stringify(pending)).not.toContain(quote);

    const admin = await adminPage(browser);
    if (process.env.CI) expect(admin, "psql could not promote an admin").not.toBeNull();
    if (!admin) test.skip(true, "cannot promote an admin (psql unavailable)");
    try {
      await admin!.goto("/admin/reviews");
      const row = admin!.getByRole("row").filter({ hasText: quote });
      await expect(row).toBeVisible({ timeout: 15_000 });
      await row.getByRole("button", { name: "Row actions" }).click();
      await admin!.getByRole("menuitem", { name: "Approve" }).click();
      await expect(admin!.getByRole("row").filter({ hasText: quote })).toHaveCount(0, { timeout: 10_000 });
    } finally {
      await admin!.context().close();
    }

    await expect
      .poll(async () => JSON.stringify(await (await api.get(`${API_URL}/api/reviews/public`)).json()), { timeout: 10_000 })
      .toContain(quote);
    await api.dispose();
  });

  test("a photo's thumbnail appears in place, without leaving the vault", async () => {
    await page.goto("/dashboard");
    const jpeg = await page.evaluate(async () => {
      const c = document.createElement("canvas");
      c.width = 640;
      c.height = 480;
      const g = c.getContext("2d")!;
      const grad = g.createLinearGradient(0, 0, 640, 480);
      grad.addColorStop(0, "#0ea5e9");
      grad.addColorStop(1, "#f97316");
      g.fillStyle = grad;
      g.fillRect(0, 0, 640, 480);
      const blob: Blob = await new Promise((r) => c.toBlob((b) => r(b!), "image/jpeg", 0.9));
      const bytes = new Uint8Array(await blob.arrayBuffer());
      let s = "";
      for (const b of bytes) s += String.fromCharCode(b);
      return btoa(s);
    });
    await uploadViaUI(page, [{ name: "smoke-photo.jpg", bytes: Buffer.from(jpeg, "base64") }]);

    // Drop the cached preview so the grid has to make it again, then stay put:
    // the tile must swap from its placeholder to the photo on its own.
    await page.evaluate(
      () =>
        new Promise<void>((resolve) => {
          const req = indexedDB.deleteDatabase("zcrypt_thumbs");
          req.onsuccess = req.onerror = req.onblocked = () => resolve();
        }),
    );
    await page.reload();
    const tile = page.locator('[data-tour="file-card"]').filter({ hasText: "smoke-photo.jpg" });
    await expect(tile).toBeVisible({ timeout: 15_000 });
    await expect(tile.locator("img")).toBeVisible({ timeout: 20_000 });
  });

  test("language switch to Arabic flips direction and translates the nav", async ({ browser }) => {
    const ctx = await freshContext(browser);
    try {
      const guest = await ctx.newPage();
      await guest.goto("/");
      await expect(guest.locator("html")).not.toHaveAttribute("dir", "rtl");
      await expect(guest.getByRole("link", { name: "Log in" }).first()).toBeVisible();
      await guest.getByLabel("Language").click();
      await guest.getByRole("menuitem", { name: "العربية" }).click();
      await expect(guest.locator("html")).toHaveAttribute("dir", "rtl");
      await expect(guest.locator("html")).toHaveAttribute("lang", "ar");
      await expect(guest.getByRole("link", { name: "تسجيل الدخول" }).first()).toBeVisible();
    } finally {
      await ctx.close();
    }
  });

  // The compression module fetches its embedded wasm from a data: URL, on the
  // page and in the crypto workers. A worker's violations never reach the
  // page's console, so the fetch is tried here under the same policy.
  test("the security policy lets the compression module load, and the pages above broke no rule", async () => {
    await page.goto("/dashboard");
    const outcome = await page.evaluate(() =>
      fetch("data:application/octet-stream;base64,AAAA").then(
        () => "loaded",
        (err: unknown) => String(err),
      ),
    );
    expect(outcome).toBe("loaded");
    expect(cspViolations).toEqual([]);
  });

  test("logout stays logged out", async () => {
    await page.goto("/dashboard");
    await page.getByRole("button", { name: "Account menu" }).click();
    await page.getByRole("button", { name: "Log out" }).click();
    await expect(page).toHaveURL(/\/login/);

    await page.goto("/dashboard");
    await expect(page).toHaveURL(/\/login/);
    await page.reload();
    await expect(page).toHaveURL(/\/login/);
    await expect(page.locator('input[type="password"]').first()).toBeVisible();
  });
});

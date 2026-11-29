import { test, expect, request, type Browser, type Page } from "@playwright/test";
import { randomBytes } from "crypto";
import { loginUser, skipTourIfShown, testEmail, testUsername } from "./helpers";

// The unlock check when an account's sharing key and master key were created
// under another passphrase than the one its files are wrapped with. That
// happens when a mistyped passphrase is accepted at a moment the app cannot
// check it. The passphrase that opens the files must still unlock the vault.

const API_URL = process.env.E2E_API_URL || "http://localhost:8080";
const PASSWORD = `Unl0ck-${randomBytes(9).toString("hex")}!`;
const FILES_PASS = "files-passphrase-2026";
const KEYS_PASS = "mistyped-passphrase-2026";
const WRONG_PASS = "never-used-passphrase-2026";
const file = { name: "split-report.bin", bytes: randomBytes(48 * 1024) };

async function signedInPage(browser: Browser, email: string): Promise<Page> {
  const ctx = await browser.newContext({ acceptDownloads: true });
  const page = await ctx.newPage();
  await loginUser(page, email, PASSWORD);
  await skipTourIfShown(page);
  return page;
}

async function typePassphrase(page: Page, passphrase: string) {
  await page.getByPlaceholder("Your encryption passphrase").fill(passphrase);
  await page.getByRole("button", { name: "Unlock", exact: true }).click();
}

test.describe("Vault unlock with account keys under another passphrase", () => {
  test.describe.configure({ mode: "serial" });
  let email: string;

  test.beforeAll(async () => {
    const api = await request.newContext();
    const probe = await api.post(`${API_URL}/api/dev/mock-storage`);
    if (process.env.CI) expect(probe.status(), "backend has no mock storage").toBe(401);
    test.skip(probe.status() !== 401, "backend has no mock storage (needs -tags=integration and DEV_MODE=true)");

    email = testEmail("unlock");
    const reg = await api.post(`${API_URL}/api/auth/register`, {
      data: { email, password: PASSWORD, username: testUsername("unlock") },
    });
    expect(reg.ok(), `register: ${reg.status()}`).toBeTruthy();
    const login = await api.post(`${API_URL}/api/auth/login`, { data: { email, password: PASSWORD } });
    const { access_token } = await login.json();
    const res = await api.post(`${API_URL}/api/dev/mock-storage`, {
      headers: { Authorization: `Bearer ${access_token}` },
    });
    expect(res.ok()).toBeTruthy();
    await api.dispose();
  });

  test("a file is uploaded under one passphrase before any account key exists", async ({ browser }) => {
    const page = await signedInPage(browser, email);
    // No account key may be created in this session.
    await page.route("**/api/keys", (route) =>
      route.request().method() === "POST" ? route.fulfill({ status: 503, body: "{}" }) : route.continue(),
    );
    await page.route("**/api/keys/master", (route) => route.fulfill({ status: 503, body: "{}" }));

    await page.getByRole("button", { name: "Upload", exact: true }).click();
    await page
      .locator('input[type="file"]')
      .first()
      .setInputFiles({ name: file.name, mimeType: "application/octet-stream", buffer: file.bytes });
    await typePassphrase(page, FILES_PASS);
    const confirm = page.getByPlaceholder("Type it again");
    await expect(confirm).toBeVisible({ timeout: 30_000 });
    await confirm.fill(FILES_PASS);
    await page.getByRole("checkbox", { name: /I understand my passphrase/ }).click();
    await page.getByRole("button", { name: "I understand, continue" }).click();
    await expect(page.getByText(/^Saved to /).or(page.getByRole("button", { name: "Clear done" })).first()).toBeVisible({
      timeout: 30_000,
    });
    await page.context().close();
  });

  test("another passphrase, accepted while the vault looks empty, creates the account keys", async ({ browser }) => {
    const ctx = await browser.newContext();
    const page = await ctx.newPage();
    // With no file to test against, the app cannot check this passphrase.
    await page.route(/\/api\/files(\?.*)?$/, (route) =>
      route.request().method() === "GET"
        ? route.fulfill({ status: 200, contentType: "application/json", body: "[]" })
        : route.continue(),
    );
    await loginUser(page, email, PASSWORD);
    await skipTourIfShown(page);

    const masterKeyStored = page.waitForResponse(
      (r) => r.url().endsWith("/api/keys/master") && r.request().method() === "PUT" && r.ok(),
      { timeout: 30_000 },
    );
    await page.getByRole("button", { name: "Vault locked, click to unlock" }).click();
    await typePassphrase(page, KEYS_PASS);
    await masterKeyStored;
    await ctx.close();
  });

  test("a passphrase that opens nothing is rejected", async ({ browser }) => {
    const page = await signedInPage(browser, email);
    await page.getByRole("button", { name: "Vault locked, click to unlock" }).click();
    await typePassphrase(page, WRONG_PASS);
    await expect(page.getByText("That passphrase doesn't match this vault.")).toBeVisible({ timeout: 30_000 });
    await page.context().close();
  });

  test("the passphrase that opens the files unlocks the vault and downloads the file", async ({ browser }) => {
    const page = await signedInPage(browser, email);
    await page.getByRole("button", { name: "Vault locked, click to unlock" }).click();
    await typePassphrase(page, FILES_PASS);
    await expect(page.getByText("That passphrase doesn't match this vault.")).toHaveCount(0);
    await expect(page.getByText(file.name, { exact: true }).first()).toBeVisible({ timeout: 30_000 });

    await page.getByText(file.name, { exact: true }).first().click({ button: "right" });
    const [download] = await Promise.all([
      page.waitForEvent("download"),
      page.getByRole("menuitem", { name: "Download" }).click(),
    ]);
    const fs = await import("fs");
    expect(fs.readFileSync(await download.path()).equals(file.bytes)).toBe(true);
    await page.context().close();
  });
});

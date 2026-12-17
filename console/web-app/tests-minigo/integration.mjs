// Runs against a real disposable Minigo deployment. Creates and removes its own fixtures.
// MINIGO_UI_URL=http://127.0.0.1:19001 MINIO_ROOT_USER=... MINIO_ROOT_PASSWORD=... node tests-minigo/integration.mjs
import { chromium } from "@playwright/test";
import assert from "node:assert/strict";
import { mkdir, readFile } from "node:fs/promises";
const origin = process.env.MINIGO_UI_URL || "http://127.0.0.1:19001";
if (!process.env.MINIO_ROOT_USER || !process.env.MINIO_ROOT_PASSWORD)
  throw new Error("Set credentials for a disposable integration deployment.");
const browser = await chromium.launch({ headless: true });
const context = await browser.newContext({
  viewport: { width: 1440, height: 1000 },
  acceptDownloads: true,
});
const page = await context.newPage();
if (process.env.MINIGO_UI_SOURCE) {
  await page.route("**/*", async (route) => {
    const requestURL = new URL(route.request().url());
    if (
      requestURL.origin === new URL(origin).origin &&
      !requestURL.pathname.startsWith("/api/")
    ) {
      const response = await route.fetch({
        url:
          process.env.MINIGO_UI_SOURCE +
          requestURL.pathname +
          requestURL.search,
      });
      await route.fulfill({ response });
    } else {
      const response = await route.fetch();
      await route.fulfill({ response });
    }
  });
}
page.on("requestfailed", (r) =>
  console.log(
    "Request failure",
    new URL(r.url()).pathname,
    r.failure()?.errorText,
  ),
);
const errors = [];
page.on("pageerror", (e) => errors.push(e.message));
const bucket = `ui-test-${Date.now()}`;
await mkdir("/private/tmp/minigo-ui-evidence", { recursive: true });
async function click(name) {
  await page.getByRole("button", { name, exact: true }).click();
}
async function submit(name) {
  await page
    .getByRole("dialog")
    .getByRole("button", { name, exact: true })
    .click();
  await page.getByRole("dialog").waitFor({ state: "hidden" });
}
async function request(path, method = "GET", body) {
  return page.evaluate(
    async ({ path, method, body }) => {
      const base = new URL(document.baseURI).pathname;
      const r = await fetch(`${base}api/v1${path}`, {
        method,
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      const text = await r.text();
      return { status: r.status, body: text ? JSON.parse(text) : {} };
    },
    { path, method, body },
  );
}
try {
  await page.goto(`${origin}/login`);
  await page
    .getByLabel("Username or access key")
    .fill(process.env.MINIO_ROOT_USER);
  await page
    .getByLabel("Password or secret key")
    .fill(process.env.MINIO_ROOT_PASSWORD);
  await click("Sign in");
  await page
    .getByRole("heading", { name: "Storage overview", exact: true })
    .waitFor();
  await page.screenshot({
    path: "/private/tmp/minigo-ui-evidence/overview-desktop.png",
    fullPage: true,
  });
  await page
    .getByRole("navigation", { name: "Main navigation" })
    .getByRole("button", { name: "Buckets", exact: true })
    .click();
  await click("Create bucket");
  await page.getByLabel("Bucket name").fill(bucket);
  await submit("Create bucket");
  await page.getByRole("heading", { name: bucket, exact: true }).waitFor();
  const name = "Unicode 日本語 + #%.txt",
    content = "Minigo console compatibility fixture\n";
  await page
    .locator("input[type=file]")
    .first()
    .setInputFiles({
      name,
      mimeType: "text/plain",
      buffer: Buffer.from(content),
    });
  await submit("Upload");
  await page.getByRole("button", { name, exact: true }).waitFor();
  const downloadPromise = page.waitForEvent("download");
  await page
    .getByRole("link", { name: `Download ${name}`, exact: true })
    .click();
  const download = await downloadPromise;
  assert.equal(await readFile(await download.path(), "utf8"), content);
  await page.getByRole("button", { name, exact: true }).click();
  await page.getByRole("heading", { name: "Metadata", exact: true }).waitFor();
  await page.getByRole("button", { name: "Preview text", exact: true }).click();
  await page.getByText(content.trim(), { exact: true }).waitFor();
  await page
    .getByRole("dialog")
    .getByRole("button", { name: "Close", exact: true })
    .click();
  await page.getByLabel("Select " + name, { exact: true }).check();
  await click("Download ZIP");
  const zipDownload = page.waitForEvent("download");
  await submit("Download ZIP");
  const archive = await zipDownload;
  assert.equal(await archive.failure(), null);
  const zipData = await readFile(await archive.path());
  assert.equal(zipData.readUInt32LE(0), 0x04034b50);
  assert.ok(zipData.includes(Buffer.from(name)));
  await click("Clear");
  await click("Settings");
  await page.getByText("Not enabled", { exact: true }).waitFor();
  await click("Edit configuration");
  await page.getByLabel("Versioning status").selectOption("Enabled");
  await page.getByLabel(`Type ${bucket} to confirm`).fill(bucket);
  await submit("Save changes");
  await page.getByText("Protected", { exact: true }).waitFor();
  await page.getByRole("tab", { name: "Lifecycle", exact: true }).click();
  await page.getByText("No lifecycle rules", { exact: true }).waitFor();
  assert.equal(
    await page
      .getByRole("button", { name: "Edit configuration", exact: true })
      .isEnabled(),
    true,
    "An absent lifecycle must remain editable",
  );
  // A new version must be shared and tagged without touching the old null version.
  await page.goto(origin + "/browser/" + bucket);
  await page.getByRole("button", { name, exact: true }).waitFor();
  const current = "Versioned fixture";
  await page
    .locator("input[type=file]")
    .first()
    .setInputFiles({
      name,
      mimeType: "text/plain",
      buffer: Buffer.from(current),
    });
  await submit("Upload");
  await page.getByText("1 of 1 files uploaded", { exact: true }).waitFor();
  const objectRoute = "/buckets/" + bucket + "/objects";
  const key = encodeURIComponent(name);
  const versions = await request(
    objectRoute +
      "?paged=true&exact=true&with_versions=true&prefix=" +
      key +
      "&limit=1",
  );
  assert.equal(versions.status, 200);
  const id = versions.body.objects[0].version_id;
  assert.ok(id && id !== "null");
  assert.ok(versions.body.next_cursor);
  const older = await request(
    objectRoute +
      "?paged=true&exact=true&with_versions=true&prefix=" +
      key +
      "&limit=1&cursor=" +
      versions.body.next_cursor,
  );
  assert.equal(older.body.objects[0].version_id, "null");
  await page.getByRole("button", { name, exact: true }).click();
  await click("Share for 1 hour");
  await page.locator("#share-link").waitFor();
  const link = await page.locator("#share-link").inputValue();
  const downloadShared = await context.request.get(link);
  assert.equal(downloadShared.status(), 200);
  assert.equal(await downloadShared.text(), current);
  await click("Edit tags");
  await page
    .getByLabel("Tags (JSON object)")
    .fill(JSON.stringify({ view: "current" }));
  await submit("Save changes");
  const metadata = objectRoute + "/metadata?details=true&prefix=" + key;
  assert.equal((await request(metadata)).body.tags.view, "current");
  assert.deepEqual((await request(metadata + "&versionID=null")).body.tags, {});
  await page.getByLabel("Select " + name, { exact: true }).check();
  await click("Rewind bucket");
  await page.getByLabel("Point in time").fill("2026-01-01T00:00");
  await submit("View snapshot");
  assert.equal(
    await page.getByRole("button", { name: "Delete selected" }).count(),
    0,
  );
  await click("Return to current objects");
  assert.equal(
    await page.getByRole("button", { name: "Delete selected" }).count(),
    0,
  );
  const removeVersion =
    objectRoute + "?prefix=" + key + "&version_id=" + encodeURIComponent(id);
  assert.equal(
    (await request(removeVersion + "&recursive=true", "DELETE")).status,
    400,
  );
  assert.equal((await request(metadata)).body.version_id, id);
  assert.equal((await request(removeVersion, "DELETE")).status, 200);
  assert.equal((await request(metadata)).body.version_id, "null");
  // Batch uploads must complete all files. Purging their versions leaves the original key alone.
  await page
    .locator("input[type=file]")
    .first()
    .setInputFiles(
      ["part-a", "part-b", "part-c", "part-d", "part-e"].map((suffix) => ({
        name: suffix + ".txt",
        mimeType: "text/plain",
        buffer: Buffer.from(suffix),
      })),
    );
  await submit("Upload");
  await page.getByText("5 of 5 files uploaded", { exact: true }).waitFor();
  const firstPage = await request(objectRoute + "?paged=true&limit=2");
  assert.equal(firstPage.body.objects.length, 2);
  assert.ok(firstPage.body.next_cursor);
  const secondPage = await request(
    objectRoute + "?paged=true&limit=2&cursor=" + firstPage.body.next_cursor,
  );
  assert.equal(
    new Set(
      [...firstPage.body.objects, ...secondPage.body.objects].map(
        (o) => o.name,
      ),
    ).size,
    4,
  );
  const batchPath = "/buckets/" + bucket + "/delete-objects";
  const firstTarget = {
    path: "part-a.txt",
    versionID: (
      await request(objectRoute + "/metadata?details=true&prefix=part-a.txt")
    ).body.version_id,
  };
  assert.ok(firstTarget.versionID);
  const invalid = await request(batchPath, "POST", [
    firstTarget,
    { path: "part-b.txt", recursive: true, versionID: firstTarget.versionID },
  ]);
  assert.equal(invalid.status, 400);
  assert.equal((await request(objectRoute + "?paged=true")).body.total, 6);
  // Each target has its own version scope. The second should create a delete marker.
  assert.equal(
    (await request(batchPath, "POST", [firstTarget, { path: "part-b.txt" }]))
      .status,
    200,
  );
  assert.equal((await request(objectRoute + "?paged=true")).body.total, 4);
  const markers = await request(
    objectRoute + "?paged=true&with_versions=true&prefix=part-b.txt",
  );
  assert.equal(markers.body.objects[0].is_delete_marker, true);
  for (const suffix of ["part-b", "part-c", "part-d", "part-e"]) {
    assert.equal(
      (
        await request(
          objectRoute + "?prefix=" + suffix + ".txt&all_versions=true",
          "DELETE",
        )
      ).status,
      200,
    );
  }
  assert.equal((await request(objectRoute + "?paged=true")).body.total, 1);
  for (const [type, create] of [
    ["users", { secretKey: "test-secret-" + bucket, status: "disabled" }],
    [
      "policies",
      {
        document: {
          Version: "2012-10-17",
          Statement: [
            {
              Effect: "Allow",
              Action: ["s3:ListBucket"],
              Resource: ["arn:aws:s3:::" + bucket],
            },
          ],
        },
      },
    ],
  ]) {
    const path = "/minigo/" + type + "/" + bucket;
    const results = await Promise.all([
      request(path, "PUT", create),
      request(path, "PUT", create),
    ]);
    assert.deepEqual(
      results.map((r) => r.status).sort(),
      [200, 409],
      JSON.stringify(results),
    );
    assert.equal(
      (await request(path, "PUT", { ...create, replace: true })).status,
      200,
    );
    assert.equal((await request(path, "DELETE")).status, 200);
  }
  for (const [label, title] of [
    ["Users", "Users"],
    ["Groups", "Groups"],
    ["Policies", "Policies"],
    ["Access keys", "Access keys"],
    ["Deployment", "Deployment"],
  ]) {
    await page
      .getByRole("navigation", { name: "Main navigation" })
      .getByRole("button", { name: label, exact: true })
      .click();
    await page.getByRole("heading", { name: title, exact: true }).waitFor();
    await page.waitForTimeout(150);
    assert.equal(
      await page.getByRole("alert").count(),
      0,
      `${label} should load without an API error`,
    );
  }
  await page
    .getByRole("navigation", { name: "Main navigation" })
    .getByRole("button", { name: "Overview", exact: true })
    .click();
  await page.setViewportSize({ width: 390, height: 844 });
  assert.equal(
    await page.evaluate(
      () => document.documentElement.scrollWidth > innerWidth,
    ),
    false,
    "Mobile overflow",
  );
  await page.screenshot({
    path: "/private/tmp/minigo-ui-evidence/overview-mobile.png",
    fullPage: true,
  });
  await click("Open navigation");
  await page
    .getByRole("dialog")
    .getByRole("button", { name: "Buckets", exact: true })
    .click();
  await page.getByRole("heading", { name: "Buckets", exact: true }).waitFor();
  assert.equal(
    await page.evaluate(
      () => document.documentElement.scrollWidth > innerWidth,
    ),
    false,
    "Mobile bucket table overflow",
  );
  await page.screenshot({
    path: "/private/tmp/minigo-ui-evidence/buckets-mobile.png",
    fullPage: true,
  });
  assert.deepEqual(errors, []);
  console.log(
    "PASS streamed ZIP, batch uploads, version deletion and paging, share/tag targeting, snapshot isolation, duplicate IAM creates, real UI login, bucket create, Unicode upload/download, metadata/text preview, versioning, admin screens, mobile navigation and overflow checks",
  );
} catch (e) {
  await page.screenshot({
    path: "/private/tmp/minigo-ui-evidence/failure.png",
    fullPage: true,
  });
  console.log(
    "Failure page",
    (await page.locator("body").innerText()).slice(-2500),
  );
  throw e;
} finally {
  try {
    await request(
      `/buckets/${bucket}/objects?prefix=${encodeURIComponent("Unicode 日本語 + #%.txt")}&all_versions=true`,
      "DELETE",
    );
    await request(`/minigo/buckets/${bucket}`, "DELETE");
  } catch {}
  await browser.close();
}

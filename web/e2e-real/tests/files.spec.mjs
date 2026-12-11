// Real StorageService attachments: browser-side SHA-256, signed PUT, confirm,
// list, preview, download, delete, quota and persistence after reload.
//
// The PNG/PDF bytes are tiny fixtures; the Hub stores and verifies the bytes the
// browser actually sent, so this exercises the production local backend.
import { expect, fileRow, openFiles, test } from "./helpers.mjs";

const PNG_BASE64 =
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==";

function pngFixture(name) {
  return {
    name,
    mimeType: "image/png",
    buffer: Buffer.from(PNG_BASE64, "base64"),
  };
}

function pdfFixture(name) {
  const body = [
    "%PDF-1.4",
    "1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj",
    "2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj",
    "3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 200 200]>>endobj",
    "trailer<</Root 1 0 R>>",
    "%%EOF",
  ].join("\n");
  return {
    name,
    mimeType: "application/pdf",
    buffer: Buffer.from(body, "utf8"),
  };
}

test("uploads, previews, downloads, deletes and persists attachments", async ({ page }) => {
  await openFiles(page);

  const suffix = crypto.randomUUID().slice(0, 8);
  const pngName = `e2e-image-${suffix}.png`;
  const pdfName = `e2e-document-${suffix}.pdf`;

  await page.getByTestId("files-input").setInputFiles([pngFixture(pngName), pdfFixture(pdfName)]);

  const pngRow = fileRow(page, pngName);
  const pdfRow = fileRow(page, pdfName);
  await expect(pngRow).toHaveCount(1, { timeout: 20_000 });
  await expect(pdfRow).toHaveCount(1, { timeout: 20_000 });
  await expect(pngRow.getByTestId("file-status")).toHaveAttribute("data-state", "verified");
  await expect(pdfRow.getByTestId("file-status")).toHaveAttribute("data-state", "verified");

  // Real usage numbers come from GetStorageUsage, not a placeholder.
  const usage = page.getByTestId("files-usage");
  await expect
    .poll(async () => Number(await usage.getAttribute("data-verified")), {
      message: "both uploads should be counted as verified",
    })
    .toBeGreaterThanOrEqual(2);
  expect(Number(await usage.getAttribute("data-quota-bytes"))).toBe(64 << 20);
  expect(Number(await usage.getAttribute("data-total-bytes"))).toBeGreaterThan(0);

  // Filters apply to the real MIME types returned by the Hub.
  await page.getByTestId("files-filter-images").click();
  await expect(pngRow).toHaveCount(1);
  await expect(pdfRow).toHaveCount(0);
  await page.getByTestId("files-filter-documents").click();
  await expect(pdfRow).toHaveCount(1);
  await expect(pngRow).toHaveCount(0);
  await page.getByTestId("files-filter-all").click();
  await expect(pngRow).toHaveCount(1);
  await expect(pdfRow).toHaveCount(1);

  // Preview renders the real bytes in an <img> served from a same-origin blob.
  await pngRow.getByTestId("file-preview").click();
  const preview = page.getByTestId("files-preview-dialog");
  await expect(preview).toBeVisible();
  const image = preview.getByTestId("files-preview-image");
  await expect(image).toBeVisible();
  await expect
    .poll(async () => image.evaluate((node) => node.complete && node.naturalWidth > 0))
    .toBe(true);
  await preview.getByTestId("files-preview-close").click();
  await expect(preview).toHaveCount(0);

  // Download uses a real CreateDownloadURL and the browser's download pipeline.
  const [download] = await Promise.all([
    page.waitForEvent("download"),
    pngRow.getByTestId("file-download").click(),
  ]);
  expect(download.suggestedFilename()).toBe(pngName);

  // A hard reload must list the same rows from PostgreSQL.
  await page.reload();
  await expect(page.getByTestId("app-view")).toBeVisible();
  await page.getByTestId("tab-files").click();
  await expect(fileRow(page, pngName)).toHaveCount(1, { timeout: 15_000 });
  await expect(fileRow(page, pdfName)).toHaveCount(1);

  // Delete with confirmation, then recompute usage.
  await fileRow(page, pdfName).getByTestId("file-delete").click();
  const dialog = page.getByTestId("files-delete-dialog");
  await expect(dialog).toBeVisible();
  await dialog.getByTestId("files-delete-confirm").click();
  await expect(fileRow(page, pdfName)).toHaveCount(0, { timeout: 15_000 });
  await expect(fileRow(page, pngName)).toHaveCount(1);
  await expect
    .poll(async () => Number(await page.getByTestId("files-usage").getAttribute("data-verified")))
    .toBe(1);
});

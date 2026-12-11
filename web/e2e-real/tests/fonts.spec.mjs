// Self-hosted type: Archivo and IBM Plex Mono must load from this origin and
// the shell must not make any cross-origin request (no CDN fonts).
import { expect, HUB_URL, test } from "./helpers.mjs";

test("self-hosted fonts load without external requests", async ({ page }) => {
  const external = [];
  const origin = new URL(HUB_URL).origin;
  page.on("request", (request) => {
    const url = new URL(request.url());
    if (url.origin !== origin) external.push(request.url());
  });

  await page.goto("/");
  await expect(page.getByTestId("login-view")).toBeVisible();

  const result = await page.evaluate(async () => {
    await document.fonts.load('14px "Archivo"');
    await document.fonts.load('12px "IBM Plex Mono"');
    await document.fonts.ready;
    return {
      archivo: document.fonts.check('14px "Archivo"'),
      plex: document.fonts.check('12px "IBM Plex Mono"'),
      faces: [...document.fonts].map((face) => `${face.family}:${face.status}`),
    };
  });

  expect(result.archivo).toBe(true);
  expect(result.plex).toBe(true);
  expect(result.faces.some((face) => face.startsWith("Archivo"))).toBe(true);
  expect(result.faces.some((face) => face.startsWith("IBM Plex Mono"))).toBe(true);
  expect(external).toEqual([]);
});

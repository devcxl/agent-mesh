// Tags. The light client renders tag badges from GetBoard/ListTasks and has no
// tag editor; the "filter" is the server-side ListTasks(tag_ids) query. This
// test proves both read paths hit real PostgreSQL tag rows.
import { expect, test } from "@playwright/test";

import {
  columnByName,
  columnLocator,
  createTask,
  getBoard,
  listTasks,
  openBoard,
  reloadBoard,
  TAG_ID,
  TAG_NAME,
  uniqueTitle,
} from "./helpers.mjs";

test("tag rows from the Hub render on a task and filter server-side", async ({ page }) => {
  await openBoard(page);

  const board = await getBoard(page);
  const tag = (board.tags || []).find((item) => item.id === TAG_ID);
  expect(tag, "seeded tag should be returned by GetBoard").toBeTruthy();
  expect(tag.name).toBe(TAG_NAME);

  const backlog = columnByName(board, "Backlog");
  const title = uniqueTitle("E2E tagged task");
  await createTask(page, { title, columnId: backlog.id, tagIds: [TAG_ID] });

  await reloadBoard(page);
  const card = columnLocator(page, "Backlog").locator(".task-card", { hasText: title });
  await expect(card).toBeVisible();
  await expect(card.locator(".badge-tag", { hasText: TAG_NAME })).toBeVisible();

  const filtered = await listTasks(page, { tagIds: [TAG_ID] });
  const tasks = filtered.tasks || [];
  expect(tasks.some((item) => item.title === title)).toBe(true);
  expect(tasks.every((item) => (item.tags || []).some((link) => link.tagId === TAG_ID))).toBe(true);
});

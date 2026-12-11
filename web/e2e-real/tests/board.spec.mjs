// Board rendering against the real TaskBoardService. The light client ships a
// read-only board, so create/move go through the same real RPCs the desktop
// uses; the browser still renders and persists them via GetBoard/ListTasks.
import {
  expect,
  test,
  columnByName,
  columnLocator,
  createTask,
  expectTaskInColumn,
  getBoard,
  listTasks,
  moveTask,
  openBoard,
  reloadBoard,
  uniqueTitle,
} from "./helpers.mjs";

test("renders the seeded canonical board from the real Hub", async ({ page }) => {
  await openBoard(page);

  for (const name of ["Backlog", "Ready", "In Progress", "Review", "Done"]) {
    await expect(columnLocator(page, name)).toBeVisible();
  }
  // Board name and description come from PostgreSQL; the counts are localized
  // copy, so assert on the number rather than the English word.
  await expect(page.getByTestId("board-meta")).toContainText("Task Board");
  await expect(page.getByTestId("board-task-count")).toHaveText(/\d+/);
  await expect(page.getByTestId("board-column-count")).toHaveText(/\d+/);
});

test("creating and moving a task persists across reloads", async ({ page }) => {
  await openBoard(page);

  const board = await getBoard(page);
  const ready = columnByName(board, "Ready");
  const done = columnByName(board, "Done");
  const title = uniqueTitle("E2E web task");

  const task = await createTask(page, { title, columnId: ready.id });
  expect(task.id).toBeTruthy();

  await reloadBoard(page);
  await expectTaskInColumn(page, "Ready", title);

  // Selecting the card renders the task detail and real ListTaskEvents data.
  await columnLocator(page, "Ready")
    .locator('[data-testid="task-card"]', { hasText: title })
    .click();
  await expect(page.getByTestId("task-detail").locator("h2")).toHaveText(title);
  await expect(page.getByTestId("task-activity")).toBeVisible();

  await moveTask(page, { taskId: task.id, targetColumnId: done.id });
  await reloadBoard(page);
  await expectTaskInColumn(page, "Done", title);
  await expect(
    columnLocator(page, "Ready").locator('[data-testid="task-card"]', { hasText: title }),
  ).toHaveCount(0);

  // A second hard reload proves the move lives in PostgreSQL, not in memory.
  await page.reload();
  await expect(page.getByTestId("app-view")).toBeVisible();
  await page.getByTestId("tab-board").click();
  await expectTaskInColumn(page, "Done", title);

  const tasks = await listTasks(page);
  const persisted = (tasks.tasks || []).find((item) => item.id === task.id);
  expect(persisted).toBeTruthy();
  expect(persisted.columnId).toBe(done.id);
});

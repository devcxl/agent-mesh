// Editable board: create, edit, drag, archive/restore, tags, tag manager,
// dependencies, and the run action. Every write goes through the real Hub; the
// only fixture is the seeded device/worktree/suggestion in PostgreSQL.
import {
  SUGGESTION_TASK_TITLE,
  TAG_ID,
  TAG_NAME,
  abortSession,
  columnByName,
  columnLocator,
  createTask,
  dragCardToColumn,
  expect,
  expectTaskInColumn,
  getBoard,
  listSessions,
  listTasks,
  openBoard,
  openTask,
  reloadBoard,
  taskCard,
  test,
  uniqueTitle,
} from "./helpers.mjs";

test("creates, edits, archives, and restores a task through the UI", async ({ page }) => {
  await openBoard(page);

  const title = uniqueTitle("UI task");
  const edited = `${title} edited`;
  await page.getByTestId("board-new-task").click();
  await expect(page.getByTestId("create-task-dialog")).toBeVisible();
  await page.getByTestId("create-task-title").fill(title);
  await page.getByTestId("create-task-description").fill("created from the browser");
  await page.getByTestId("create-task-column").selectOption({ label: "Ready" });
  await page.getByTestId("create-task-priority").selectOption("P1");
  await page.getByTestId("create-task-submit").click();
  await expect(page.getByTestId("create-task-dialog")).toBeHidden();
  await expectTaskInColumn(page, "Ready", title);

  // The create action selects the new task, so the inspector is already open.
  await expect(page.getByTestId("task-title")).toHaveText(title);
  await page.getByTestId("task-edit-toggle").click();
  await page.getByTestId("task-edit-title").fill(edited);
  await page.getByTestId("task-edit-priority").selectOption("P2");
  await page.getByTestId("task-edit-review").fill("reviewed in the browser");
  await page.getByTestId("task-edit-save").click();
  await expect(page.getByTestId("task-title")).toHaveText(edited);
  await expect(page.getByTestId("task-detail")).toContainText("P2");
  await expectTaskInColumn(page, "Ready", edited);

  // Hard reload proves the edit came from PostgreSQL, not local state.
  await reloadBoard(page);
  await expectTaskInColumn(page, "Ready", edited);
  await openTask(page, edited);
  await expect(page.getByTestId("task-edit-toggle")).toBeVisible();

  await page.getByTestId("task-archive").click();
  await expect(
    columnLocator(page, "Ready").locator('[data-testid="task-card"]', { hasText: edited }),
  ).toHaveCount(0);
  await expect(page.getByTestId("task-archived-banner")).toBeVisible();

  // The Archived filter reveals the card and its detail action restores it. The
  // drawer overlays the toolbar, so close it before touching board controls.
  await page.getByTestId("task-detail-close").click();
  await page.getByTestId("board-archived-filter").click();
  await expectTaskInColumn(page, "Ready", edited);
  await openTask(page, edited);
  await expect(page.getByTestId("task-archived-banner")).toBeVisible();
  await page.getByTestId("task-restore").click();
  await expect(page.getByTestId("task-archived-banner")).toHaveCount(0);

  await page.getByTestId("task-detail-close").click();
  await page.getByTestId("board-archived-filter").click();
  await expectTaskInColumn(page, "Ready", edited);
});

test("drags cards between and within columns, and persists the order", async ({ page }) => {
  await openBoard(page);
  const board = await getBoard(page);
  const backlog = columnByName(board, "Backlog");
  const ready = columnByName(board, "Ready");

  const moving = uniqueTitle("Drag task");
  await createTask(page, { title: moving, columnId: backlog.id });
  const first = uniqueTitle("Order A");
  const second = uniqueTitle("Order B");
  await createTask(page, { title: first, columnId: ready.id });
  await createTask(page, { title: second, columnId: ready.id });
  await reloadBoard(page);

  await dragCardToColumn(page, moving, "Ready");
  await expectTaskInColumn(page, "Ready", moving);
  await reloadBoard(page);
  await expectTaskInColumn(page, "Ready", moving);

  // Move the first card below the second: the midpoint position must persist.
  await dragCardToColumn(page, first, "Ready", "bottom");
  const titlesAfterDrag = await columnLocator(page, "Ready")
    .locator(".card-title")
    .allTextContents();
  expect(titlesAfterDrag.indexOf(first)).toBeGreaterThan(titlesAfterDrag.indexOf(second));

  await reloadBoard(page);
  const titlesAfterReload = await columnLocator(page, "Ready")
    .locator(".card-title")
    .allTextContents();
  expect(titlesAfterReload.indexOf(first)).toBeGreaterThan(titlesAfterReload.indexOf(second));
});

test("adds and removes a tag, creates one inline, and accepts a suggestion", async ({ page }) => {
  await openBoard(page);
  const board = await getBoard(page);
  const backlog = columnByName(board, "Backlog");

  const title = uniqueTitle("Tagged task");
  await createTask(page, { title, columnId: backlog.id });
  await reloadBoard(page);
  await openTask(page, title);

  await page.getByTestId("task-tag-add-select").selectOption(TAG_ID);
  await page.getByTestId("task-tag-add-submit").click();
  const seededChip = page.getByTestId("task-tag-chip").filter({ hasText: TAG_NAME });
  await expect(seededChip).toBeVisible();

  const filtered = await listTasks(page, { tagIds: [TAG_ID] });
  expect((filtered.tasks || []).some((task) => task.title === title)).toBe(true);

  await seededChip.getByTestId("task-tag-remove").click();
  await expect(page.getByTestId("task-tag-chip").filter({ hasText: TAG_NAME })).toHaveCount(0);

  const inlineName = `e2e-inline-${crypto.randomUUID().slice(0, 8)}`;
  await page.getByTestId("task-tag-new-name").fill(inlineName);
  await page.getByTestId("task-tag-new-submit").click();
  await expect(page.getByTestId("task-tag-chip").filter({ hasText: inlineName })).toBeVisible();

  // The seeded classifier run surfaces as a pending suggestion on its task.
  await reloadBoard(page);
  await openTask(page, SUGGESTION_TASK_TITLE);
  const suggestion = page.getByTestId("tag-suggestion").filter({ hasText: TAG_NAME }).first();
  await expect(suggestion).toBeVisible();
  await suggestion.getByTestId("tag-suggestion-accept").click();
  await expect(page.getByTestId("task-tag-chip").filter({ hasText: TAG_NAME })).toBeVisible();
  await expect(page.getByTestId("tag-suggestion").filter({ hasText: TAG_NAME })).toHaveCount(0);
});

test("creates and archives a tag in the tag manager", async ({ page }) => {
  await openBoard(page);
  await page.getByTestId("board-tag-manager").click();
  const dialog = page.getByTestId("tag-manager-dialog");
  await expect(dialog).toBeVisible();

  const name = `e2e-managed-${crypto.randomUUID().slice(0, 8)}`;
  await page.getByTestId("tag-manager-name").fill(name);
  await page.getByTestId("tag-manager-description").fill("created by the tag manager");
  await page.getByTestId("tag-manager-save").click();

  const row = page.getByTestId("tag-manager-item").filter({ hasText: name });
  await expect(row).toBeVisible();
  await expect(page.getByTestId("board-tag-filter").filter({ hasText: name })).toBeVisible();

  await row.getByTestId("tag-manager-archive").click();
  await expect(row).toContainText("Archived");
  await expect(page.getByTestId("board-tag-filter").filter({ hasText: name })).toHaveCount(0);

  await row.getByTestId("tag-manager-restore").click();
  await expect(page.getByTestId("board-tag-filter").filter({ hasText: name })).toBeVisible();
  await page.getByTestId("tag-manager-cancel").click();
  await expect(dialog).toBeHidden();
});

test("adds and removes a dependency from the inspector", async ({ page }) => {
  await openBoard(page);
  const board = await getBoard(page);
  const backlog = columnByName(board, "Backlog");

  const dependent = uniqueTitle("Dependent task");
  const blocker = uniqueTitle("Blocker task");
  await createTask(page, { title: dependent, columnId: backlog.id });
  const blockerTask = await createTask(page, { title: blocker, columnId: backlog.id });
  await reloadBoard(page);
  await openTask(page, dependent);

  await page.getByTestId("task-dep-select").selectOption(blockerTask.id);
  await page.getByTestId("task-dep-add").click();
  const dep = page.getByTestId("task-dep-item").filter({ hasText: blocker });
  await expect(dep).toBeVisible();
  await expect(page.getByTestId("task-dep-status")).toHaveAttribute("data-allowed", "false");

  await dep.getByTestId("task-dep-remove").click();
  await expect(dep).toHaveCount(0);
  await expect(page.getByTestId("task-dep-status")).toHaveAttribute("data-allowed", "true");
});

test("confirms a WIP override and retries the move", async ({ page }) => {
  await openBoard(page);
  const board = await getBoard(page);
  const backlog = columnByName(board, "Backlog");
  const review = columnByName(board, "Review");

  const occupant = uniqueTitle("WIP occupant");
  const candidate = uniqueTitle("WIP candidate");
  await createTask(page, { title: occupant, columnId: review.id });
  await createTask(page, { title: candidate, columnId: backlog.id });
  await reloadBoard(page);

  await dragCardToColumn(page, candidate, "Review");
  await expect(page.getByTestId("wip-dialog")).toBeVisible();
  await page.getByTestId("wip-confirm").click();
  await expect(page.getByTestId("wip-dialog")).toBeHidden();
  await expectTaskInColumn(page, "Review", candidate);
});

test("queues a run with no worker online, badges the card, and clears after abort", async ({
  page,
}) => {
  await openBoard(page);
  const board = await getBoard(page);
  const ready = columnByName(board, "Ready");
  const title = uniqueTitle("Run task");
  const task = await createTask(page, { title, columnId: ready.id });
  await reloadBoard(page);
  await openTask(page, title);

  await page.getByTestId("task-run").click();
  await expect(page.getByTestId("run-task-dialog")).toBeVisible();
  await expect(page.getByTestId("run-task-budget")).toHaveValue("5.000000");
  await page.getByTestId("run-task-submit").click();

  const result = page.getByTestId("run-task-result");
  await expect(result).toBeVisible();
  await expect(result).toHaveAttribute("data-state", "queued");
  // The notice must describe a queued dispatch, never a started session.
  const notice = result.getByTestId("run-task-notice");
  await expect(notice).toHaveAttribute("data-state", "queued");
  await expect(notice).toContainText("Queued for a worker");
  await expect(notice).not.toContainText("Session started");
  await expect(result.getByTestId("run-task-queue-reason")).toContainText("device_offline");

  // "View queued sessions" lands on the queued filter, not an unfiltered list.
  await page.getByTestId("run-task-open-sessions").click();
  await expect(page.getByTestId("view-session")).toBeVisible();
  await expect(page.locator('[data-session-filter="QUEUED"]')).toHaveClass(/is-on/);
  await expect(page.getByTestId("session-row").filter({ hasText: title })).toBeVisible();
  await page.getByTestId("tab-board").click();

  // Resolve the real queued session through ListSessions.
  const queued = await listSessions(page, { status: "SESSION_STATUS_QUEUED" });
  const queuedSession = (queued.sessions || []).find(
    (session) => (session.taskId || session.task_id) === task.id,
  );
  expect(queuedSession).toBeTruthy();

  // The card carries a queued badge, and it survives a hard reload.
  await expect(taskCard(page, title).getByTestId("task-queued-badge")).toBeVisible();
  await reloadBoard(page);
  await expect(taskCard(page, title).getByTestId("task-queued-badge")).toBeVisible();

  // The badge opens the queued session, and the title maps to exactly one row.
  await taskCard(page, title).getByTestId("task-queued-badge").click();
  await expect(page.getByTestId("view-session")).toBeVisible();
  const row = page.getByTestId("session-row").filter({ hasText: title });
  await expect(row).toBeVisible();
  await expect(row).toHaveCount(1);

  // Abort the queued session through the real Hub; the badge must clear.
  await page.getByTestId("tab-board").click();
  await abortSession(page, { sessionId: queuedSession.id });
  await reloadBoard(page);
  await expect(taskCard(page, title).getByTestId("task-queued-badge")).toHaveCount(0);
});

test("reuses an existing open session instead of starting a second one", async ({ page }) => {
  await openBoard(page);
  const board = await getBoard(page);
  const ready = columnByName(board, "Ready");
  const title = uniqueTitle("Reuse task");
  const task = await createTask(page, { title, columnId: ready.id });
  await reloadBoard(page);
  await openTask(page, title);

  // First run queues a real session because the seeded worker is offline.
  await page.getByTestId("task-run").click();
  await page.getByTestId("run-task-submit").click();
  const result = page.getByTestId("run-task-result");
  await expect(result).toHaveAttribute("data-state", "queued");
  const firstQueued = await listSessions(page, {
    status: "SESSION_STATUS_QUEUED",
    taskId: task.id,
  });
  const firstSession = (firstQueued.sessions || [])[0];
  expect(firstSession).toBeTruthy();
  await page.getByTestId("run-task-close").click();

  // A second start must return that same session and say "reusing", not start.
  await page.getByTestId("task-run").click();
  await page.getByTestId("run-task-submit").click();
  await expect(result).toHaveAttribute("data-state", "reused");
  const notice = result.getByTestId("run-task-notice");
  await expect(notice).toHaveAttribute("data-state", "reused");
  await expect(notice).toContainText("Reusing");
  await expect(notice).not.toContainText("Session started");

  // The existing session opens once; the dialog stays until dismissed.
  await expect(page.getByTestId("view-session")).toBeVisible();
  const row = page.getByTestId("session-row").filter({ hasText: title });
  await expect(row).toHaveCount(1);
  await page.getByTestId("run-task-close").click();
  await expect(page.getByTestId("run-task-dialog")).toBeHidden();

  // The Hub still has exactly one open session for this task, and it is the
  // session the reused response pointed at.
  const queued = await listSessions(page, {
    status: "SESSION_STATUS_QUEUED",
    taskId: task.id,
  });
  expect((queued.sessions || []).length).toBe(1);
  expect(queued.sessions[0].id).toBe(firstSession.id);
});

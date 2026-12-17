// Pointer-based drag and drop for the Kanban board.
//
// HTML5 drag events are unreliable in automation and unavailable to touch and
// keyboard users, so the board uses pointer events, a dimmed source card, and a
// drop marker. The controller only reports "task -> column, index"; BoardView
// owns position math and the MoveTask RPC. A movement threshold keeps plain
// clicks working.

const DRAG_THRESHOLD = 5;
const TOUCH_HOLD_MS = 250;

export class BoardDragController {
  constructor({ root, onMove }) {
    this.root = root;
    this.onMove = onMove || (() => {});
    this.pending = null;
    this.drag = null;
    this.touchTimer = null;
    this.suppressClick = false;
    this.bind();
  }

  bind() {
    if (!this.root) return;
    this.root.addEventListener("pointerdown", (event) => this.onPointerDown(event));
  }

  onPointerDown(event) {
    if (event.button !== 0) return;
    const card = event.target.closest?.('[data-testid="task-card"]');
    if (!card) return;
    if (card.classList.contains("is-archived")) return;
    if (card.classList.contains("is-dragging")) return;

    const isTouch = event.pointerType === "touch";
    this.pending = {
      card,
      taskId: card.dataset.taskId || "",
      pointerId: event.pointerId,
      startX: event.clientX,
      startY: event.clientY,
      isTouch,
      touchReady: !isTouch,
    };
    if (isTouch) {
      this.touchTimer = setTimeout(() => {
        if (this.pending) this.pending.touchReady = true;
      }, TOUCH_HOLD_MS);
    }
    this.moveHandler = (moveEvent) => this.onPointerMove(moveEvent);
    this.upHandler = (upEvent) => this.onPointerUp(upEvent);
    this.cancelHandler = () => this.cancel();
    this.keyHandler = (keyEvent) => {
      if (keyEvent.key === "Escape") this.cancel();
    };
    window.addEventListener("pointermove", this.moveHandler, { passive: false });
    window.addEventListener("pointerup", this.upHandler);
    window.addEventListener("pointercancel", this.cancelHandler);
    window.addEventListener("keydown", this.keyHandler);
  }

  onPointerMove(event) {
    if (!this.pending) return;
    if (this.drag && event.pointerId !== this.drag.pointerId) return;
    const dx = event.clientX - this.pending.startX;
    const dy = event.clientY - this.pending.startY;
    if (!this.drag) {
      if (Math.hypot(dx, dy) < DRAG_THRESHOLD) return;
      if (this.pending.isTouch && !this.pending.touchReady) {
        this.cancel();
        return;
      }
      this.startDrag(event);
    }
    if (!this.drag) return;
    event.preventDefault();
    this.updateTarget(event.clientX, event.clientY);
    this.autoScroll(event.clientX, event.clientY);
  }

  startDrag(event) {
    const { card } = this.pending;
    const marker = document.createElement("div");
    marker.className = "drop-marker";
    marker.setAttribute("aria-hidden", "true");

    this.drag = {
      pointerId: event.pointerId,
      card,
      marker,
      targetColumnId: "",
      targetIndex: 0,
      targetBody: null,
    };
    card.classList.add("is-dragging");
    document.body.classList.add("is-dragging");
    for (const column of this.root.querySelectorAll(".board-column")) {
      column.classList.add("is-drop-enabled");
    }
    this.updateTarget(event.clientX, event.clientY);
  }

  updateTarget(x, y) {
    const element = document.elementFromPoint(x, y);
    const body = element?.closest?.(".col-body");
    const column = element?.closest?.(".board-column");
    if (!body || !column) {
      // Pointer left the grid: clear the pending target so releasing outside the
      // board is a cancel, not a move to the last hovered column.
      this.drag.targetColumnId = "";
      this.drag.marker.remove();
      for (const item of this.root.querySelectorAll(".col-body")) {
        item.classList.remove("is-drop-target");
      }
      return;
    }
    const columnId = column.dataset.columnId || "";
    if (!columnId) return;

    const cards = [...body.querySelectorAll('[data-testid="task-card"]')].filter(
      (card) => card !== this.drag.card && !card.classList.contains("is-dragging"),
    );
    let index = cards.findIndex((card) => {
      const rect = card.getBoundingClientRect();
      return y < rect.top + rect.height / 2;
    });
    if (index === -1) index = cards.length;

    const marker = this.drag.marker;
    marker.remove();
    if (cards[index]) body.insertBefore(marker, cards[index]);
    else body.appendChild(marker);

    for (const item of this.root.querySelectorAll(".col-body")) {
      item.classList.toggle("is-drop-target", item === body);
    }
    this.drag.targetColumnId = columnId;
    this.drag.targetIndex = index;
    this.drag.targetBody = body;
  }

  autoScroll(x, y) {
    const scroller = this.root.closest(".board-scroll");
    if (!scroller) return;
    const rect = scroller.getBoundingClientRect();
    const edge = 48;
    if (x < rect.left + edge) scroller.scrollLeft -= 14;
    else if (x > rect.right - edge) scroller.scrollLeft += 14;
    if (y < rect.top + edge) scroller.scrollTop -= 10;
    else if (y > rect.bottom - edge) scroller.scrollTop += 10;
  }

  onPointerUp(event) {
    if (!this.pending) return;
    const drag = this.drag;
    if (!drag) {
      this.teardown();
      return;
    }
    if (event.pointerId !== drag.pointerId) return;

    const targetColumnId = drag.targetColumnId;
    const targetIndex = drag.targetIndex;
    const taskId = drag.card.dataset.taskId || "";
    // The card's click handler fires after pointerup; swallow exactly that one
    // click so dropping does not also open the inspector.
    this.suppressClick = true;
    window.setTimeout(() => {
      this.suppressClick = false;
    }, 250);
    this.cleanupDom();
    this.teardown();
    if (targetColumnId && taskId) this.onMove(taskId, targetColumnId, targetIndex);
    // If the pointer never crossed a column body the optimistic drag is a no-op.
  }

  cancel() {
    this.cleanupDom();
    this.teardown();
  }

  cleanupDom() {
    if (!this.drag) return;
    this.drag.marker.remove();
    this.drag.card.classList.remove("is-dragging");
    document.body.classList.remove("is-dragging");
    for (const item of this.root.querySelectorAll(".board-column")) {
      item.classList.remove("is-drop-enabled");
    }
    for (const item of this.root.querySelectorAll(".col-body")) {
      item.classList.remove("is-drop-target");
    }
    this.drag = null;
  }

  teardown() {
    if (this.touchTimer) {
      clearTimeout(this.touchTimer);
      this.touchTimer = null;
    }
    this.pending = null;
    window.removeEventListener("pointermove", this.moveHandler);
    window.removeEventListener("pointerup", this.upHandler);
    window.removeEventListener("pointercancel", this.cancelHandler);
    window.removeEventListener("keydown", this.keyHandler);
  }

  // consumeSuppressedClick reports and clears the click that follows a drop.
  consumeSuppressedClick() {
    const suppressed = this.suppressClick;
    this.suppressClick = false;
    return suppressed;
  }

  // stop releases listeners when the workspace changes or the view resets.
  stop() {
    this.cleanupDom();
    this.teardown();
  }
}

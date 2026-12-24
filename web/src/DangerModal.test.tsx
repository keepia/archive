// The focus moves of a dialog (AppModal, also as DangerModal): VoiceOver in
// Safari names the dialog and an empty first field only when the dialog
// itself had the focus before the field (pklnx/archivum#254).
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { useState } from "react";
import { afterEach, expect, it } from "vitest";
import { AppModal, DangerModal } from "./DangerModal";
import { TextInput } from "./fields";

let stop = () => {};
afterEach(() => {
  stop();
  cleanup();
});

/** Every element that takes the focus from now on, in order. */
function focusMoves(): EventTarget[] {
  const moves: EventTarget[] = [];
  const on = (e: FocusEvent) => moves.push(e.target!);
  document.addEventListener("focusin", on);
  stop = () => document.removeEventListener("focusin", on);
  return moves;
}

// Counter-proofs: AppModal without the focus on the dialog (the first
// expectation fails); the opener stored after it (the last one fails).
it.each([
  ["AppModal", AppModal],
  ["DangerModal", DangerModal],
])("%s: the focus goes to the dialog, then to the marked field, and back to the opener on closing", (_name, Dialog) => {
  function Page() {
    const [open, setOpen] = useState(false);
    return (
      <>
        <button type="button" onClick={() => setOpen(true)}>
          Open
        </button>
        {open && (
          <Dialog modalHeading="Add" primaryButtonText="Add" secondaryButtonText="Cancel" onRequestClose={() => setOpen(false)}>
            <TextInput id="name" labelText="Name" data-modal-primary-focus="" value="" onChange={() => {}} />
          </Dialog>
        )}
      </>
    );
  }
  render(<Page />);
  const opener = screen.getByRole("button", { name: "Open" });
  opener.focus();
  const moves = focusMoves();
  fireEvent.click(opener);
  expect(moves).toEqual([screen.getByRole("dialog"), screen.getByLabelText("Name")]);

  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(document.activeElement).toBe(opener);
});

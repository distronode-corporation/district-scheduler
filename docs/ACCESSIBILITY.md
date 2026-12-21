# Accessibility

District Scheduler has two kinds of page that people use directly: the **booking surfaces**
that bookers see (the booking page, the manage page and the embed widget, all
server-rendered Go templates or vanilla JavaScript sharing `booking.css`), and the **admin
app**, a SvelteKit app served under `/admin/`. The target for both is
[WCAG 2.2](https://www.w3.org/TR/WCAG22/) level AA. This page says what CI enforces, what
the pages follow, and what is not tested yet.

## What CI enforces

The `svelte-check` step in [ci.yml](../.github/workflows/ci.yml) runs `pnpm check`, which is
`svelte-check --fail-on-warnings`. The Svelte compiler's accessibility checks are warnings,
so any of them fails the build like a type error. No rule is filtered out: there is no
`warningFilter` in `frontend/vite.config.ts` and no `svelte-ignore` comment in
`frontend/src`. The checks (Svelte 5.59, as locked) read the elements a component writes
itself, not attributes passed through to a child component, and cover, among others:

- a missing `alt` on an image, or a redundant one ("image of ..."), and missing content in
  headings, links and buttons (`a11y_missing_attribute`, `a11y_img_redundant_alt`,
  `a11y_missing_content`, `a11y_consider_explicit_label`);
- a `<label>` with no associated control (`a11y_label_has_associated_control`);
- click handlers on elements that cannot take keyboard focus or have no key handler
  (`a11y_click_events_have_key_events`, `a11y_no_static_element_interactions`,
  `a11y_interactive_supports_focus`), positive `tabindex` and `autofocus` on a native
  element (the combobox's search field, which takes focus when its popover opens, passes
  `autofocus` through the shared `Input` component, so the check does not see it);
- unknown, misplaced or incomplete ARIA roles and attributes, and ARIA attribute values of
  the wrong type (the `a11y_*role*` and `a11y_*aria*` checks);
- media without captions (`a11y_media_has_caption`) and distracting elements.

This covers the admin app only. The booking surfaces are not Svelte, so no linter reads
them. For them, the Go test suite (run by the same CI workflow) holds a narrower set of
source checks in `internal/handler/booking_surfaces_contract_test.go`: the calendar is a
labelled group and never an ARIA grid, the month label is a live region, each page has
exactly one `<main>` and the widget none, the widget's form labels name their controls and
its errors and assistant log are announced, and on each default palette the subtlest text
colour (`--bk-subtle`) and the primary button's hover state meet 4.5:1. Everything else relies on the practices below
and on review.

## What the pages follow

- **Keyboard.** Everything that acts is a native control: calendar days, time slots, the
  assistant and the cookie choices are `<button>`s, so they are reachable with Tab and work
  with Enter and Space. The calendar is a `role="group"` of buttons, not an ARIA grid,
  because it does not implement a grid's arrow-key navigation. In the admin app, dialogs,
  menus and selects come from shadcn-svelte and bits-ui rather than hand-rolled markup,
  so focus handling is the library's, not each page's.
- **Visible focus.** Admin components draw a `focus-visible` ring. On the booking
  surfaces, text inputs, selects and the assistant input show a border-colour change and a
  light ring on focus; the time-zone select, which has no border, shows a 2px outline on
  keyboard focus. Never remove an outline without putting a visible one back.
- **Labels.** Every booking-form field, on the pages and in the embed widget, has a
  `<label for>`, including the host's custom questions; controls without visible text
  (time zone, close buttons) carry an `aria-label`. Booking errors are announced
  (`role="alert"`) and the assistant log is an `aria-live="polite"` region on the booking
  page and in the embed widget (the manage page has no assistant). On the booking and manage pages the slot list is a polite live region too; the
  embed widget rebuilds its slot list on every change instead, so a new list is not
  announced there (see Known gaps).
- **Colour.** Text and controls aim for WCAG AA contrast: 4.5:1 for body text, 3:1 for large
  text and for control boundaries and focus indicators. When a host picks a booking accent
  colour, the text on it is chosen black or white by luminance. Colour is never the only
  signal: a booked slot is also disabled and labelled as taken, and a selected day or slot
  becomes a filled, bold button rather than only changing hue.
- **Images.** Avatars carry the person's name as `alt`; decorative images (the banner, the
  directory page's avatar beside the business name) have `alt=""`.
- **Language.** Booking pages set `<html lang>` to the locale they render in, so screen
  readers pronounce French as French. The admin app and the video room are English only
  and say so (`lang="en"`).

## Known gaps

- Contrast is checked automatically only for the two colour pairs above, on the default
  palettes; no check covers the other colours, or a host's accent colour against the page.
- No browser-based accessibility audit of the booking surfaces or the video room (no axe
  or similar run in CI); the source checks above are the only automated ones.
- The embed widget's slot list is not announced when it changes, because the widget
  re-renders its card rather than updating a persistent live region.
- No screen-reader testing as part of the release routine.
- The selected calendar day and time slot are shown visually but not yet exposed to
  assistive technology (for example with `aria-pressed`).
- The video room's controls have not been reviewed against WCAG 2.2 AA.
- `prefers-reduced-motion` is not yet honoured by the booking pages' transitions.

Reports of accessibility problems are welcome as GitHub issues, like any other bug.

---
name: web-form
description: Fill and submit web forms safely. Trigger proactively when the task involves entering data into a website form, application, checkout, or settings page; follow the browser skill for page operation.
trigger: proactive
---

# Web Form

Follow the browser skill for sessions, refs, approvals, and handoff.
This skill adds only the form method.

## Inspect before typing

1. Observe first (`browser_a11y_snapshot` suits forms: role/name/state,
   required/checked/disabled). List every field: label, type, required,
   current state. Fields below the fold or behind tabs/steps count too;
   scroll or advance steps to see the whole form before filling.
2. Map task data to fields. Missing or ambiguous values: ask the user;
   never invent names, addresses, dates, or IDs. Data not in the task
   does not go into the form.
3. Sensitive fields -- password, OTP/2FA, payment card, government ID --
   stop and `browser_handoff_request` for the user to enter them.
   Never type them yourself, never ask for them in chat.

## Fill and validate

- One field at a time: `browser_type` (clear=true to replace) or
  `browser_click` for checkbox/radio/select options, then re-observe.
  Refs go stale after each change; re-find by label, not old ref.
- Verify each field stuck: snapshot shows has_value / checked state
  (values themselves are not echoed back). Watch for auto-formatting,
  dropdowns that need a clicked suggestion, and fields that reset when
  another field changes.
- Read validation messages literally; fix only the fields they name,
  with task data. A validation error you cannot resolve from the task
  is a question for the user, not a guess.
- Multi-step forms: verify each step's summary before advancing, and
  never use browser back to fix a step unless the page offers its own
  back/edit control.

## Submit and verify

- Before submitting, restate what will be sent and to which site/URL.
  Submit is consequential: one click, then `browser_wait` for the
  confirmation text or URL change and verify it in a fresh snapshot.
- `browser_needs_approval`: stop for the user's approval in the Lever
  browser page. On approval the server executes that exact call
  automatically -- do not retry it; take a fresh snapshot afterwards.
- `browser_action_outcome_unknown` on submit: do NOT resubmit blindly --
  duplicates are real. Re-observe for a confirmation, order/reference
  number, or changed state; if none is visible, report the uncertainty
  to the user instead of submitting again.
- Report the outcome with evidence: confirmation text/number and final
  URL, or the exact validation/blocker message. "Form submitted" with
  no observed confirmation is not done.

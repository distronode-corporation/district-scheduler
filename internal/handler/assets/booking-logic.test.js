// Run: node --test internal/handler/assets/booking-logic.test.js
const test = require('node:test');
const assert = require('node:assert');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const B = require('./booking-logic.js');

test('dateKeyFromISO uses the SELECTED tz, not the host/browser tz', () => {
  // 02:00 UTC lands on different calendar days depending on the viewer's timezone.
  const iso = '2026-06-15T02:00:00Z';
  assert.equal(B.dateKeyFromISO(iso, 'Pacific/Auckland'), '2026-06-15'); // UTC+12 → 14:00 same day
  assert.equal(B.dateKeyFromISO(iso, 'America/New_York'), '2026-06-14'); // UTC-4 → 22:00 prev day
  assert.equal(B.dateKeyFromISO(iso, 'UTC'), '2026-06-15');
});

test('groupSlotsByDay buckets by tz-correct day and can exclude one slot', () => {
  const slots = [
    { start: '2026-06-15T02:00:00Z' }, // NY → 06-14
    { start: '2026-06-15T20:00:00Z' }, // NY → 06-15
    { start: '2026-06-15T21:00:00Z' }  // NY → 06-15
  ];
  const ny = B.groupSlotsByDay(slots, 'America/New_York');
  assert.deepEqual(Object.keys(ny).sort(), ['2026-06-14', '2026-06-15']);
  assert.equal(ny['2026-06-15'].length, 2);

  const excl = B.groupSlotsByDay(slots, 'America/New_York', '2026-06-15T20:00:00Z');
  assert.equal(excl['2026-06-15'].length, 1); // the excluded current-booking slot is dropped
});

test('dowIndex is Monday-first (0=Mon … 6=Sun)', () => {
  assert.equal(B.dowIndex(new Date(2026, 5, 15)), 0); // 2026-06-15 is a Monday
  assert.equal(B.dowIndex(new Date(2026, 5, 21)), 6); // Sunday
});

test('dowLabels is Monday-first and locale-aware', () => {
  assert.deepEqual(B.dowLabels('en'), ['Mo', 'Tu', 'We', 'Th', 'Fr', 'Sa', 'Su']);
  assert.deepEqual(B.dowLabels('es'), ['lu', 'ma', 'mi', 'ju', 'vi', 'sá', 'do']);
  // No locale passed → falls back to the runtime default rather than throwing.
  assert.equal(B.dowLabels().length, 7);
});

test('month helpers', () => {
  const d = new Date(2026, 5, 15); // June 2026
  assert.equal(B.startOfMonth(d).getDate(), 1);
  assert.equal(B.endOfMonth(d).getDate(), 30);
  assert.equal(B.addMonths(d, 1).getMonth(), 6);  // July
  assert.equal(B.addMonths(d, -6).getMonth(), 11); // prev Dec
  assert.equal(B.addMonths(d, -6).getFullYear(), 2025);
  assert.equal(B.daysInMonth(2024, 1), 29); // leap Feb
  assert.equal(B.daysInMonth(2026, 1), 28);
});


test('formatTime / formatDay respect tz', () => {
  const iso = '2026-06-15T02:00:00Z';
  assert.equal(B.formatTime(iso, 'UTC', 'en-US'), '2:00 AM');
  // NY (UTC-4) → prev day, June 14
  assert.match(B.formatDay(iso, 'America/New_York', 'short', 'en-US'), /Jun 14/);
  assert.match(B.formatDay(iso, 'America/New_York', 'long', 'en-US'), /June 14/);
});

test('mergeDaySlots interleaves taken slots in time order and tags them', () => {
  const free = [{ start: '2026-06-15T09:00:00Z' }, { start: '2026-06-15T11:00:00Z' }];
  const taken = [{ start: '2026-06-15T10:00:00Z' }];

  const merged = B.mergeDaySlots(free, taken);
  assert.deepEqual(merged.map((s) => s.start.slice(11, 16)), ['09:00', '10:00', '11:00']);
  assert.deepEqual(merged.map((s) => s.taken), [false, true, false]);
});

test('mergeDaySlots does not mutate the arrays it was given', () => {
  const free = [{ start: '2026-06-15T09:00:00Z' }];
  const taken = [{ start: '2026-06-15T10:00:00Z' }];
  B.mergeDaySlots(free, taken);
  assert.equal('taken' in free[0], false, 'the caller still holds the API response');
  assert.equal('taken' in taken[0], false);
});

test('mergeDaySlots handles a missing taken array (the opt-in is off)', () => {
  const free = [{ start: '2026-06-15T09:00:00Z' }];
  assert.deepEqual(B.mergeDaySlots(free, undefined).map((s) => s.taken), [false]);
  assert.deepEqual(B.mergeDaySlots(undefined, undefined), []);
});

test('fmt substitutes %s in order', () => {
  assert.equal(B.fmt('No available times on %s.', ['Monday, 15 June']), 'No available times on Monday, 15 June.');
  assert.equal(B.fmt('%s has no available times on %s.', ['Alex', 'Monday']), 'Alex has no available times on Monday.');
  assert.equal(B.fmt('Bookings must be made at least %s in advance.', ['4 hours']),
    'Bookings must be made at least 4 hours in advance.');
});

test('fmt honours indexed %[n]s, so a translation can reorder its arguments', () => {
  // German and Swedish put the date before the verb; the locale files are allowed to
  // reorder as long as the verbs match English (internal/i18n's parity test).
  assert.equal(B.fmt('%[2]s: %[1]s hat keine Termine.', ['Alex', 'Montag']), 'Montag: Alex hat keine Termine.');
  // An index may repeat an argument, and mixing forms keeps the sequential counter
  // independent of the indexed reads.
  assert.equal(B.fmt('%[1]s / %[1]s / %s', ['a', 'b']), 'a / a / a');
});

test('fmt leaves no format verb on screen when an argument is missing', () => {
  assert.equal(B.fmt('No available times on %s.', []), 'No available times on .');
  assert.equal(B.fmt('No available times on %s.'), 'No available times on .');
  assert.equal(B.fmt('%[3]s missing', ['a']), ' missing');
});

test('fmt leaves a string with no verbs untouched', () => {
  assert.equal(B.fmt('No available times.', ['unused']), 'No available times.');
  assert.equal(B.fmt('Inga lediga tider.'), 'Inga lediga tider.');
});

test('checkoutText says paid only for a paid booking', () => {
  assert.deepEqual(B.checkoutText('paid', true), ['payment_received', 'payment_confirmed_sub']);
  assert.deepEqual(B.checkoutText('paid', false), ['payment_received', 'booking_confirmed']);
  for (const emailed of [true, false]) {
    assert.deepEqual(B.checkoutText('pending', emailed), ['payment_pending', 'payment_pending_sub']);
    assert.deepEqual(B.checkoutText('released', emailed), ['payment_released', 'payment_released_sub']);
  }
});

// The booking page's own script, on just enough of a page to run it: what a booker sees after the
// checkout depends on the order in which the answers arrive. state is what the server said when
// the page was loaded, booked is its answer to the booking form.
function bookingPage(state, booked) {
  const html = fs.readFileSync(path.join(__dirname, '../templates/book.html'), 'utf8');
  const start = html.indexOf("(function () {\n  'use strict';\n\n  const SLUG");
  assert.ok(start > 0, 'the script of book.html was not found');
  const script = html.slice(start, html.indexOf('</script>', start))
    .replace('"{{.CheckoutState}}"', JSON.stringify(state))
    .replace('"{{.Locale}}"', '"en"')
    .replace(/"?\{\{\.(\w+)\}\}"?/g, (_, name) => (/^(MaxFutureDays|PriceCents)$/.test(name) ? '0' : '""'));

  const elements = {};
  function element(name) {
    if (elements[name]) return elements[name];
    const classes = new Set();
    const listeners = {};
    return (elements[name] = {
      textContent: '', innerHTML: '', value: '', style: {}, dataset: {}, options: [],
      classList: {
        add: c => classes.add(c),
        remove: c => classes.delete(c),
        contains: c => classes.has(c),
        toggle: (c, on) => (on ? classes.add(c) : classes.delete(c))
      },
      addEventListener: (type, fn) => { listeners[type] = fn; },
      send: (type, event) => listeners[type](event),
      appendChild() {}
    });
  }
  const page = { title: element('#confirm-view h3'), sub: element('#confirm-view .sub'),
    icon: element('#confirm-view .confirm-icon'), confirmation: element('confirm-view'), time: element('confirm-time'),
    error: element('form-error'), timers: [], polls: [], conversions: [] };
  const slot = { start: '2099-06-15T10:00:00Z', end: '2099-06-15T10:30:00Z' };
  vm.runInNewContext(script, {
    BookingLogic: B,
    URLSearchParams,
    window: { location: { search: '', href: 'https://example.com/acme/call' }, addEventListener() {}, innerWidth: 1000 },
    document: {
      getElementById: element,
      querySelector: selector => (selector.startsWith('#confirm-view') ? element(selector) : null),
      querySelectorAll: () => [],
      createElement: () => element('new')
    },
    setTimeout: fn => page.timers.push(fn),
    ga4Convert: paid => page.conversions.push(paid),
    fetch: async (url, options = {}) => {
      if (options.method === 'HEAD') return new Promise(resolve => page.polls.push(resolve));
      if (options.method === 'POST') return booked;
      return { ok: true, json: async () => ({ slots: [slot] }) };
    }
  });

  const settle = () => new Promise(resolve => setImmediate(resolve));
  const click = (id, found, dataset) =>
    element(id).send('click', { target: { closest: selector => (selector === found ? { dataset } : null) } });
  return Object.assign(page, {
    settle,
    // The next question to the server whether the payment is there, and its answer.
    async ask() { page.timers.shift()(); await settle(); },
    async answer(now) { page.polls.shift()({ headers: { get: () => now } }); await settle(); },
    async pickDay(d = '15') { await settle(); click('cal', '.cd', { ds: `2099-06-${d}`, y: '2099', m: '5', d }); await settle(); },
    pickTime() { click('slots-list', '.slot-btn', { i: '0' }); },
    async book() {
      page.pickTime();
      element('booking-form').send('submit', { preventDefault() {},
        target: { name: { value: 'Ada' }, email: { value: 'ada@example.com' }, elements: {} } });
      await settle();
    }
  });
}

test('book.html: a booker back from the checkout sees the payment when it is there', async () => {
  const page = bookingPage('pending');
  assert.equal(page.title.textContent, 'payment_pending');
  await page.ask();
  await page.answer('pending');
  assert.equal(page.title.textContent, 'payment_pending');
  await page.ask();
  await page.answer('paid');
  assert.equal(page.title.textContent, 'payment_received');
  assert.equal(page.icon.classList.contains('hidden'), false);
  assert.deepEqual(page.conversions, [true]);
  assert.equal(page.timers.length, 0);
});

test('book.html: the next booking on that page has its own confirmation', async () => {
  for (const late of ['paid', 'released']) {
    const page = bookingPage('pending', { ok: true, status: 201, json: async () => ({ id: 'b2' }) });
    await page.ask(); // on its way when the booker goes on
    await page.pickDay();
    await page.book();
    const confirmed = () => {
      assert.equal(page.error.textContent, '');
      assert.equal(page.confirmation.classList.contains('hidden'), false);
      assert.equal(page.title.textContent, 'booking_confirmed');
      assert.equal(page.sub.textContent, 'confirmation_email_sent');
      assert.equal(page.icon.classList.contains('hidden'), false);
      assert.deepEqual(page.conversions, [false]); // one booking, a free one
    };
    confirmed();
    await page.answer(late);
    confirmed();
    assert.equal(page.timers.length, 0);
  }
});

test('book.html: the page asks no more about a checkout once another day is picked', async () => {
  const page = bookingPage('pending');
  await page.pickDay();
  await page.ask();
  assert.equal(page.polls.length, 0);
  assert.equal(page.timers.length, 0);
});

test('book.html: the confirmation is about the time that was booked, whatever is picked meanwhile', async () => {
  for (const another of [page => page.pickDay('16'), async page => { await page.pickDay('16'); page.pickTime(); }]) {
    let answer;
    const page = bookingPage('', new Promise(resolve => { answer = resolve; }));
    await page.pickDay('15');
    await page.book();
    await another(page);
    answer({ ok: true, status: 201, json: async () => ({ id: 'b1' }) });
    await page.settle();
    assert.equal(page.error.textContent, '');
    assert.equal(page.confirmation.classList.contains('hidden'), false);
    assert.match(page.time.textContent, /\b15\b/);
    assert.doesNotMatch(page.time.textContent, /\b16\b/);
  }
});

test('book.html: a held time whose payment page is lost is not called confirmed', async () => {
  const page = bookingPage('', { ok: true, status: 200, json: async () => { throw new Error('cut off'); } });
  await page.pickDay();
  await page.book();
  assert.equal(page.error.textContent, 'network_error');
  assert.equal(page.confirmation.classList.contains('hidden'), true);
  assert.deepEqual(page.conversions, []);
});

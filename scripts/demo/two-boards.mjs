// Records the "one card, two boards" clip used for the animated GIF: a support ticket that is also on the
// engineering board. Run against a seeded demo instance (scripts/demo/seed.sh); the script places the existing
// support card on Platform Sprint's In progress column and adds a short escalation comment, then records:
// support board -> card sheet (Boards row) -> engineering board -> the same card -> card sheet again.
//
//   DEMO_DIR=... WEAVE_BASE_URL=... PW_CORE=... PW_CHROMIUM=... node scripts/demo/two-boards.mjs
//
// Output: $DEMO_DIR/two-boards/*.webm (1280x720, light theme, captions from the demo overlay).
//
// To make the GIF (docs/card-two-boards.gif):
//   ffmpeg -i $DEMO_DIR/two-boards/*.webm -vf scale=1120:-1 -vsync 0 $DEMO_DIR/frames/f%04d.png
//   python3 scripts/demo/two-boards-ending.py $DEMO_DIR/two-boards/end-support.{png,json} \
//     $DEMO_DIR/two-boards/end-engineering.{png,json} $DEMO_DIR/end.png
//   python3 scripts/demo/gif.py $DEMO_DIR/frames docs/card-two-boards.gif --width 1000 --colors 160 --step 2 \
//     --end $DEMO_DIR/end.png --end-seconds 3.4

import fs from 'fs';
import {BASE, DEMO_DIR, state as S, launch, newCtx, overlay, driver} from './lib.mjs';

const OUT = DEMO_DIR + '/two-boards';
fs.rmSync(OUT, {recursive: true, force: true});
fs.mkdirSync(OUT, {recursive: true});

const NAME = 'Customer cannot export a board';
const b = await launch();

// ---- set up the scenario: the support card is escalated to the engineering board (same card, a placement)
const api = await newCtx(b, {user: 'avery'});
const tree = await (await api.request.get(`${BASE}/api/v1/boards/${S.desk}/tree`)).json();
let card = null;
for (const l of tree.item.lists || []) for (const c of l.cards || []) if (c.name === NAME) card = c;
if (!card) throw new Error(`support card not found: ${NAME}`);
await api.request.post(`${BASE}/api/v1/cards/${card.id}/placements`, {data: {listId: S.lists['In progress']}});
const support = await newCtx(b, {user: 'riley'});
await support.request.post(`${BASE}/api/v1/cards/${card.id}/comments`, {data: {text: 'Escalated to Platform: exports over 5k cards time out.'}});
await support.close();
await api.close();

// ---- record
const ctx = await newCtx(b, {width: 1280, height: 720, theme: 'light', record: OUT});
await overlay(ctx);
const p = await ctx.newPage();
const d = driver(p, OUT + '/text');
const tile = () => p.locator('.boards-tile', {hasText: NAME}).first();

async function circle(loc, laps = 3) {
  const bb = await loc.boundingBox();
  if (!bb) return;
  const cx = bb.x + bb.width / 2, cy = bb.y + bb.height / 2;
  const rx = bb.width / 2 + 18, ry = bb.height / 2 + 12, steps = 36;
  for (let lap = 0; lap < laps; lap++) {
    for (let i = 0; i <= steps; i++) {
      const t = (i / steps) * Math.PI * 2;
      await d.move(cx + Math.cos(t) * rx, cy + Math.sin(t) * ry, 26);
    }
  }
}

// Support side.
await p.goto(`${BASE}/boards/${S.desk}`);
await p.waitForSelector('.boards-tile');
await d.sleep(700);
await d.caption('Support: a customer cannot export their board');
await circle(tile(), 2);
await d.sleep(250);

await d.click(tile());
await p.waitForSelector('#card-modal');
await d.sleep(900);
await p.locator('#card-modal [data-prop="boards"]').scrollIntoViewIfNeeded();
await d.sleep(500);
await d.caption('The same card is also on Platform Sprint');
await d.hover(p.locator('#card-modal [data-prop="boards"]'));
await d.sleep(1400);
await p.keyboard.press('Escape');
await d.sleep(450);

// Engineering side: the very same card, in the sprint.
await p.goto(`${BASE}/boards/${S.board}`);
await p.waitForSelector('.boards-tile');
await d.sleep(700);
await d.caption('Engineering: the same card, not a copy');
await circle(tile(), 2);
await d.hover(tile().locator('.boards-also'));
await d.sleep(1200);

await ctx.close();

// ---- ending stills: the same card ringed on each board, composited side by side after the recording
async function still(user, url, name) {
  const c = await newCtx(b, {width: 1280, height: 720, theme: 'light', user});
  const pg = await c.newPage();
  await pg.goto(BASE + url);
  await pg.waitForSelector('.boards-tile');
  await pg.waitForTimeout(500);
  const t = pg.locator('.boards-tile', {hasText: NAME}).first();
  await t.scrollIntoViewIfNeeded();
  await pg.waitForTimeout(250);
  const colEl = await t.evaluateHandle(el => el.closest('.boards-col'));
  const cb = await colEl.asElement().boundingBox();
  const tb = await t.boundingBox();
  await t.evaluate(el => {
    el.style.outline = '3px solid #3e63dd';
    el.style.outlineOffset = '3px';
    el.style.borderRadius = '8px';
  });
  await pg.waitForTimeout(150);
  await pg.screenshot({path: `${OUT}/${name}.png`});
  fs.writeFileSync(`${OUT}/${name}.json`, JSON.stringify({col: cb, tile: tb, vp: {w: 1280, h: 720}}));
  await c.close();
}
await still('riley', `/boards/${S.desk}`, 'end-support');
await still('avery', `/boards/${S.board}`, 'end-engineering');

await b.close();
console.log('recorded', OUT);

// The two servers of a household for the suites about the box at home: the
// main server, where anna is signed in, and the box. What
// clients/webos/src/lib/home.test.ts has as serve(). A test reaches it with
// CreateObject("testHousehold"): Reset() for the usual state (below), Set(name,
// value) for another one, Calls() for what was asked since Clear(), RunTasks()
// to run the Tasks that wait, Press(scene, key) for the remote, CloseChannel()
// before a test starts it again, and Global(field) for a field of m.global.

const { createHmac } = require('node:crypto');
const { types } = require('@rokucommunity/brs');
const { Component, str, runTasks, press, closeChannel } = require('./device.cjs');

const { ValueKind, BrsInvalid, BrsBoolean, RoArray } = types;

const MAIN = 'https://films.example.net';
const BOX = 'http://192.168.1.20:7070';
const KEY = '0f'.repeat(32);

const usual = {
  up: true, // the box is there
  hangs: false, // it isn't, and there is nobody to say so
  mainUp: true, // the main server does
  late: 0, // how long either takes for the hub, in milliseconds
  helloLate: 0, // and the box to say that it is the one
  speed: 1, // how much faster time goes by while something waits for an answer
  key: KEY, // what the server at the box's address proves with
  ip: '192.168.1.20', // where its answers come from
  onMain: true,
  signsIn: 'anna', // whom the box signs in, once the code is approved
  approved: false,
  signOutOn: '', // a path: somebody signs out while the request for it is out
  mainExpired: '', // an access token that has run out
  boxExpired: '',
  mainDead: false, // renewing the sign-in is refused
  boxDead: false,
  homesCode: 200,
  page: false, // a proxy answers for the main server, with a page of its own
  id: 'o1',
  homeKey: KEY,
  near: 'true', // "true", "false" or "null"
  boxes: 1,
  transfer: '', // an item that another device has sent to this Roku, on the box
  user: 'anna',
};
let state = { ...usual };
let calls = [];
let sent = {};
let polls = 0;
let used = [];

const ok = (data, code = 200) => ({ code, body: JSON.stringify({ data }) });
const no = (code) => ({ code, body: JSON.stringify({ error: { code: 'X', message: 'x' } }) });
const pair = (user, n) => ({ access_token: `access-${user}-${n}`, refresh_token: `refresh-${user}-${n}`, asset_token: 'asset', user_id: user, username: user });

const { rokuRegistry } = globalThis;
globalThis.rokuServe = ({ method, url, headers, body }) => {
  const u = new URL(url);
  // An AA key that isn't quoted is lower case, on a Roku too.
  const auth = headers.Authorization ?? headers.authorization ?? '';
  calls.push(`${method} ${u.origin}${u.pathname}${auth ? ` ${auth}` : ''}`);
  if (body) sent[u.pathname] = body;
  if (u.pathname === '/api/v1/outpost/hello') sent.hello = JSON.stringify({ headers, query: Object.fromEntries(u.searchParams) });
  if (u.pathname === state.signOutOn) for (const k of [...rokuRegistry.keys()]) if (/token|user|home_box/.test(k)) rokuRegistry.delete(k);
  const main = u.origin === MAIN;
  if (main ? !state.mainUp : u.origin !== BOX || !state.up) return state.hangs ? null : { code: -7 };
  const at = main ? 'main' : 'box';
  const hub = () => ({ ...ok({}), late: state.late });
  if (u.pathname === '/api/v1/auth/refresh') {
    const token = JSON.parse(body).refresh_token;
    if (state[`${at}Dead`] || used.includes(at + token)) return no(401);
    used.push(at + token);
    return ok(pair(state.user, used.length + 1));
  }
  if (auth && auth === `Bearer ${state[`${at}Expired`]}`) return no(401);
  if (main) {
    if (u.pathname === '/api/v1/outposts/home') {
      if (state.page) return { code: state.homesCode, body: '404 page not found' };
      if (state.homesCode !== 200) return no(state.homesCode);
      const home = { id: state.id, name: 'Cabin', key: state.homeKey, addresses: ['http://192.168.1.99:7070', BOX], near: JSON.parse(state.near) };
      return ok(Array.from({ length: state.boxes }, () => home));
    }
    if (u.pathname === '/api/v1/auth/pair/claim') state.approved = true;
    return u.pathname.endsWith('/tried') ? { code: 204, body: '' } : hub();
  }
  if (u.pathname === '/api/v1/outpost/hello') {
    const text = ['onscreen outpost at home', u.searchParams.get('person'), u.searchParams.get('at'), u.searchParams.get('nonce')].join('\n');
    return { ...ok({ proof: createHmac('sha256', Buffer.from(state.key, 'hex')).update(text).digest('hex') }), ip: state.ip, late: state.helloLate };
  }
  if (u.pathname === '/api/v1/auth/pair/code') return ok({ pin: '123456', device_token: 'device', on_main: state.onMain }, 201);
  if (u.pathname === '/api/v1/auth/pair/poll') return ++polls < 2 || !state.approved ? { code: 202, body: '{"status":"pending"}' } : ok(pair(state.signsIn, 1));
  if (u.pathname === '/api/v1/playback/transfer/claim' && state.transfer) return ok({ item_id: state.transfer, position_ms: 0 });
  return hub();
};

class Household extends Component {
  constructor() {
    super('testHousehold', [
      ['Set', [['name', ValueKind.String], ['value', ValueKind.Dynamic]], ValueKind.Void, (name, value) => {
        state[name.value] = value instanceof BrsBoolean ? value.toBoolean() : value.getValue();
        globalThis.rokuSpeed = state.speed;
        return BrsInvalid.Instance;
      }],
      ['Reset', [], ValueKind.Void, () => { state = { ...usual }; globalThis.rokuSpeed = 1; calls = []; sent = {}; polls = 0; used = []; return BrsInvalid.Instance; }],
      ['Clear', [], ValueKind.Void, () => { calls = []; sent = {}; return BrsInvalid.Instance; }],
      ['RunTasks', [], ValueKind.Object, function () { return new RoArray(runTasks(this.interpreter).map(str)); }],
      ['Press', [['scene', ValueKind.Object], ['key', ValueKind.String]], ValueKind.Void, function (scene, key) { press(this.interpreter, scene, key.value); return BrsInvalid.Instance; }],
      ['CloseChannel', [], ValueKind.Void, () => (closeChannel(), BrsInvalid.Instance)],
      ['Global', [['field', ValueKind.String]], ValueKind.Dynamic, (field) => types.mGlobal.get(field)],
      ['Calls', [], ValueKind.Object, () => new RoArray(calls.map(str))],
      // The body of the last request with a path (JSON), "" without one.
      ['Sent', [['path', ValueKind.String]], ValueKind.String, (path) => str(sent[path.value] ?? '')],
    ]);
  }
}
types.BrsObjects.set('testHousehold', () => new Household());

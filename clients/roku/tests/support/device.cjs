// The parts of a Roku that the brs interpreter doesn't have and the channel
// needs for its requests: the registry, roHMAC, roUrlTransfer and Task nodes.
// Loaded with `node -r` before brs (scripts/run-tests.mjs) for the suites that
// ask for it.
//
// A transfer goes to globalThis.rokuServe({ method, url, headers, body }),
// which answers { code, body, ip, late } like a server (late: after so many
// milliseconds), or null for one that never answers
// (tests/support/household.cjs).
//
// A Task whose control is set to RUN waits until the test has it run (runTasks),
// so a test decides what happens before it is done.

const { createHmac } = require('node:crypto');
const { types } = require('@rokucommunity/brs');
const stdlib = require('@rokucommunity/brs/lib/stdlib');

const { BrsComponent, BrsString, BrsBoolean, BrsInvalid, Int32, Callable, StdlibArgument, ValueKind } = types;

function define(component, name, args, returns, impl) {
  return new Callable(name, {
    signature: { args: args.map(([n, kind]) => new StdlibArgument(n, kind)), returns },
    impl: (interpreter, ...given) => {
      component.interpreter = interpreter;
      return impl.apply(component, given);
    },
  });
}

class Component extends BrsComponent {
  constructor(name, methods) {
    super(name);
    this.kind = ValueKind.Object;
    this.registerMethods({ [name]: methods.map((m) => define(this, ...m)) });
  }
  toString() { return `<Component: ${this.componentName}>`; }
  equalTo() { return BrsBoolean.False; }
}

const str = (s) => new BrsString(s);
const yes = BrsBoolean.True;

// Nobody has to wait here. A test can have time go by faster for wait().
globalThis.rokuSpeed = 1;
stdlib.Sleep.call = () => BrsInvalid.Instance;
stdlib.Wait.call = (interpreter, ms, port) => port.wait(interpreter, ms.getValue() / globalThis.rokuSpeed);

// ── roRegistrySection ─────────────────────────────────────────────────

const registry = new Map();
globalThis.rokuRegistry = registry;

class RegistrySection extends Component {
  constructor(section) {
    const at = (key) => `${section}/${key.value}`;
    super('roRegistrySection', [
      ['Exists', [['key', ValueKind.String]], ValueKind.Boolean, (key) => BrsBoolean.from(registry.has(at(key)))],
      ['Read', [['key', ValueKind.String]], ValueKind.String, (key) => str(registry.get(at(key)) ?? '')],
      ['Write', [['key', ValueKind.String], ['value', ValueKind.String]], ValueKind.Boolean, (key, value) => (registry.set(at(key), value.value), yes)],
      ['Delete', [['key', ValueKind.String]], ValueKind.Boolean, (key) => BrsBoolean.from(registry.delete(at(key)))],
      ['Flush', [], ValueKind.Boolean, () => yes],
    ]);
  }
}

// ── roHMAC ────────────────────────────────────────────────────────────

const bytes = (byteArray) => Buffer.from(byteArray.getElements().map((n) => n.getValue()));

class Hmac extends Component {
  constructor() {
    super('roHMAC', [
      ['Setup', [['digest', ValueKind.String], ['key', ValueKind.Object]], ValueKind.Int32, function (digest, key) {
        this.digest = digest.value;
        this.secret = bytes(key);
        return new Int32(0);
      }],
      ['Process', [['message', ValueKind.Object]], ValueKind.Object, function (message) {
        return new types.RoByteArray(new Uint8Array(createHmac(this.digest, this.secret).update(bytes(message)).digest()));
      }],
    ]);
  }
}

// ── roUrlTransfer ─────────────────────────────────────────────────────

class UrlEvent extends Component {
  constructor(id, answer) {
    super('roUrlEvent', [
      ['GetInt', [], ValueKind.Int32, () => new Int32(1)],
      ['GetSourceIdentity', [], ValueKind.Int32, () => new Int32(id)],
      ['GetResponseCode', [], ValueKind.Int32, () => new Int32(answer.code)],
      ['GetString', [], ValueKind.String, () => str(answer.body ?? '')],
      ['GetTargetIpAddress', [], ValueKind.String, () => str(answer.ip ?? '')],
    ]);
  }
}

let transfers = 0;

class UrlTransfer extends Component {
  constructor() {
    const send = (self, method, body) => globalThis.rokuServe({ method: self.verb ?? method, url: self.url, headers: self.headers, body });
    const start = (self, method, body) => {
      const answer = send(self, method, body);
      if (answer?.late) {
        const due = performance.now() + answer.late / globalThis.rokuSpeed;
        const { port } = self;
        const next = port.getNextMessage.bind(port);
        let event = new UrlEvent(self.id, answer);
        port.getNextMessage = () => {
          if (!event || performance.now() < due) return next();
          const now = event;
          event = null;
          return now;
        };
      } else if (answer) {
        self.port.pushMessage(new UrlEvent(self.id, answer));
      }
      return yes;
    };
    super('roUrlTransfer', [
      ['SetUrl', [['url', ValueKind.String]], ValueKind.Void, function (url) { this.url = url.value; return BrsInvalid.Instance; }],
      ['AddHeader', [['name', ValueKind.String], ['value', ValueKind.String]], ValueKind.Boolean, function (name, value) { this.headers[name.value] = value.value; return yes; }],
      ['SetRequest', [['verb', ValueKind.String]], ValueKind.Void, function (verb) { this.verb = verb.value; return BrsInvalid.Instance; }],
      ['SetMessagePort', [['port', ValueKind.Object]], ValueKind.Void, function (port) { this.port = port; return BrsInvalid.Instance; }],
      ['SetCertificatesFile', [['path', ValueKind.String]], ValueKind.Boolean, () => yes],
      ['SetMinimumTransferRate', [['bytes', ValueKind.Int32], ['seconds', ValueKind.Int32]], ValueKind.Boolean, () => yes],
      ['RetainBodyOnError', [['retain', ValueKind.Boolean]], ValueKind.Boolean, () => yes],
      ['GetIdentity', [], ValueKind.Int32, function () { return new Int32(this.id); }],
      ['AsyncCancel', [], ValueKind.Boolean, () => yes],
      ['AsyncGetToString', [], ValueKind.Boolean, function () { return start(this, 'GET'); }],
      ['AsyncPostFromString', [['body', ValueKind.String]], ValueKind.Boolean, function (body) { return start(this, 'POST', body.value); }],
      ['PostFromString', [['body', ValueKind.String]], ValueKind.Int32, function (body) { return new Int32(send(this, 'POST', body.value)?.code ?? 0); }],
    ]);
    this.headers = {};
    this.id = ++transfers;
  }
}

// ── Task nodes ────────────────────────────────────────────────────────

let tasks = [];

class Task extends types.RoSGNode {
  constructor(name) {
    super([], name);
    this.registerDefaultFields([
      { name: 'control', type: 'string' },
      { name: 'state', type: 'string', value: 'init' },
      { name: 'functionName', type: 'string' },
    ]);
  }
  set(index, value, ...rest) {
    if (index.value.toLowerCase() === 'control' && value.value === 'RUN' && !tasks.includes(this)) tasks.push(this);
    return super.set(index, value, ...rest);
  }
  run(interpreter) {
    const component = interpreter.environment.nodeDefMap.get(this.nodeSubtype.toLowerCase());
    interpreter.inSubEnv((sub) => {
      sub.environment.setM(this.m);
      sub.environment.setRootM(this.m);
      sub.environment.hostNode = this;
      const name = this.get(str('functionName')).value;
      try {
        sub.getCallableFunction(name).call(sub);
      } catch (e) {
        if (e?.constructor?.name !== 'ReturnValue') throw e; // that is a plain "return"
      }
      return BrsInvalid.Instance;
    }, component.environment);
    super.set(str('state'), str('done'));
  }
}

/** Runs the Tasks that wait. What they start waits for the next time. */
function runTasks(interpreter) {
  const now = tasks;
  tasks = [];
  for (const t of now) t.run(interpreter);
  return now.map((t) => t.nodeSubtype);
}

/** A key of the remote. */
function press(interpreter, node, key) {
  const component = interpreter.environment.nodeDefMap.get(node.nodeSubtype.toLowerCase());
  interpreter.inSubEnv((sub) => {
    sub.environment.setM(node.m);
    sub.environment.setRootM(node.m);
    sub.environment.hostNode = node;
    try {
      sub.getCallableFunction('onKeyEvent').call(sub, str(key), yes);
    } catch (e) {
      if (e?.constructor?.name !== 'ReturnValue') throw e; // that is a plain "return"
    }
    return BrsInvalid.Instance;
  }, component.environment);
}

/** The channel was closed: its Tasks and m.global are gone, the registry stays. */
function closeChannel() {
  tasks = [];
  types.mGlobal.fields.clear();
}

class BeaconScene extends types.Scene {
  constructor(name) {
    super([], name);
    this.appendMethods([define(this, 'signalBeacon', [['name', ValueKind.String]], ValueKind.Void, () => BrsInvalid.Instance)]);
  }
}

// The interpreter's own has a fire that nothing can be written to.
class Timer extends types.RoSGNode {
  constructor(name) {
    super([], name);
    this.registerDefaultFields([
      { name: 'control', type: 'string' },
      { name: 'repeat', type: 'boolean' },
      { name: 'duration', type: 'float' },
      { name: 'fire', type: 'boolean' },
    ]);
  }
}

types.NodeFactory.addNodeTypes([
  ['Task', (name) => new Task(name)],
  ['Scene', (name) => new BeaconScene(name)],
  ['Timer', (name) => new Timer(name)],
]);

types.BrsObjects.set('roRegistrySection', (_, section) => new RegistrySection(section.value), 1);
types.BrsObjects.set('roHMAC', () => new Hmac());
types.BrsObjects.set('roUrlTransfer', () => new UrlTransfer());

module.exports = { Component, str, runTasks, press, closeChannel };

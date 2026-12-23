import { describe, expect, it } from 'vitest';
import { HEAD_SEC, NativeVideo, SPEED_LEAD_SEC, onHomeNetwork, type NativeTransport } from './nativeVideo';
import type { NativeEvent } from '../shell';

/** The last command posted (the TV apps target ES2020: no Array#at). */
const last = <T,>(xs: T[]): T | undefined => xs[xs.length - 1];

/** A shell stand-in: what was posted, and a way to answer. */
function fakeShell() {
  const posted: Record<string, unknown>[] = [];
  let listener: ((e: NativeEvent) => void) | null = null;
  const transport: NativeTransport = {
    post: (c) => (posted.push(c), true),
    subscribe: (fn) => ((listener = fn), () => (listener = null)),
  };
  const send = (ev: string, gen: number, extra: Partial<NativeEvent> = {}) =>
    listener?.({ ev, gen, t: 0, d: 120, ...extra });
  return { posted, transport, send };
}

function recorder(v: NativeVideo) {
  const seen: string[] = [];
  for (const t of ['emptied', 'loadstart', 'durationchange', 'loadedmetadata', 'loadeddata', 'canplay', 'play', 'playing', 'pause', 'waiting', 'seeking', 'seeked', 'timeupdate', 'ended', 'error', 'ratechange']) {
    v.addEventListener(t, () => seen.push(t));
  }
  return seen;
}

describe('NativeVideo', () => {
  it('loads with the HDR hint and plays events back in browser order', async () => {
    const shell = fakeShell();
    const v = new NativeVideo(shell.transport);
    const seen = recorder(v);
    v.hdr = true;
    v.src = 'https://srv/media/stream/f1';
    expect(shell.posted).toEqual([{ op: 'load', url: 'https://srv/media/stream/f1', gen: 1, hdr: true, dv: false }]);
    expect(v.paused).toBe(true);
    expect(v.readyState).toBe(0);

    shell.send('loadedmetadata', 1);
    expect(v.duration).toBe(120);
    expect(v.readyState).toBe(4);
    await v.play();
    shell.send('state', 1, { state: 'playing' });
    shell.send('time', 1, { t: 1.5 });
    expect(v.currentTime).toBe(1.5);
    expect(seen).toEqual(['emptied', 'loadstart', 'durationchange', 'loadedmetadata', 'loadeddata', 'canplay', 'play', 'playing', 'timeupdate']);
    expect(last(shell.posted)).toEqual({ op: 'play' });
  });

  it("drops a replaced source's late events", () => {
    const shell = fakeShell();
    const v = new NativeVideo(shell.transport);
    v.src = 'a';
    v.src = 'b';
    const seen = recorder(v);
    shell.send('loadedmetadata', 1);
    shell.send('ended', 1);
    expect(seen).toEqual([]);
    shell.send('loadedmetadata', 2);
    expect(seen).toContain('loadedmetadata');
  });

  it('seeks, holding the target until the shell has got there', () => {
    const shell = fakeShell();
    const v = new NativeVideo(shell.transport);
    v.src = 'a';
    shell.send('loadedmetadata', 1);
    const seen = recorder(v);
    v.currentTime = 42;
    expect(last(shell.posted)).toEqual({ op: 'seek', t: 42 });
    expect(v.seeking).toBe(true);
    shell.send('time', 1, { t: 3 });
    expect(v.currentTime).toBe(42);
    shell.send('seeked', 1, { t: 42.04 });
    expect(v.seeking).toBe(false);
    expect(v.currentTime).toBeCloseTo(42.04);
    expect(seen).toEqual(['seeking', 'seeked', 'timeupdate']);
  });

  it('ends as a browser does: pause, then ended, at the duration', async () => {
    const shell = fakeShell();
    const v = new NativeVideo(shell.transport);
    v.src = 'a';
    shell.send('loadedmetadata', 1);
    await v.play();
    const seen = recorder(v);
    shell.send('ended', 1, { t: 119.9 });
    expect(v.ended).toBe(true);
    expect(v.paused).toBe(true);
    expect(v.currentTime).toBe(120);
    expect(seen).toEqual(['timeupdate', 'pause', 'ended']);
  });

  it('pauses once, whoever asks first', async () => {
    const shell = fakeShell();
    const v = new NativeVideo(shell.transport);
    v.src = 'a';
    shell.send('loadedmetadata', 1);
    // The shell sits paused before the first play: no 'pause'.
    shell.send('state', 1, { state: 'paused' });
    await v.play();
    const seen = recorder(v);
    v.pause();
    shell.send('state', 1, { state: 'paused' });
    expect(seen).toEqual(['pause']);
    // A pause from the console itself (the Guide) reads as one too.
    await v.play();
    shell.send('state', 1, { state: 'playing' });
    shell.send('state', 1, { state: 'paused' });
    expect(seen.filter((s) => s === 'pause')).toHaveLength(2);
  });

  it('says when the console would start a growing playlist past its head', () => {
    // What the shell sends for a playlist without an end: TimeSpan.MaxValue.
    const d = 922337203685.4775;
    const late = (extra: Partial<NativeEvent>) => {
      const shell = fakeShell();
      const v = new NativeVideo(shell.transport);
      v.src = 'a';
      shell.send('loadedmetadata', 1, extra);
      return v.startsLate;
    };
    // 60 s listed: it opened at 0:28.
    expect(late({ d, s: [0, 48] })).toBe(true);
    // Little listed yet: at the head, as it is.
    expect(late({ d, s: [0, 8] })).toBe(false);
    // A file, or a playlist that is finished.
    expect(late({ d: 5400, s: [0, 5400] })).toBe(false);
    expect(HEAD_SEC).toBeGreaterThan(0);
  });

  it("reports a failure with HTMLMediaElement's code", () => {
    const shell = fakeShell();
    const v = new NativeVideo(shell.transport);
    v.src = 'a';
    const seen = recorder(v);
    shell.send('error', 1, { code: 4, msg: 'SourceNotSupported' });
    expect(v.error).toEqual({ code: 4, message: 'SourceNotSupported' });
    expect(seen).toEqual(['error']);
  });

  it('releases the source on removeAttribute and says when it is active', () => {
    const shell = fakeShell();
    const v = new NativeVideo(shell.transport);
    const active: boolean[] = [];
    v.onActive = (a) => active.push(a);
    v.src = 'a';
    expect(v.getAttribute('src')).toBe('a');
    v.removeAttribute('src');
    v.load();
    expect(v.getAttribute('src')).toBeNull();
    expect(last(shell.posted)).toEqual({ op: 'stop' });
    expect(active).toEqual([true, false]);
  });

  it('takes HLS and files the console plays', () => {
    const shell = fakeShell();
    const v = new NativeVideo(shell.transport);
    expect(v.canPlayType('application/vnd.apple.mpegurl')).toBe('maybe');
    expect(v.canPlayType('video/x-matroska')).toBe('maybe');
    expect(v.canPlayType('video/webm')).toBe('');
  });

  it('exposes the seekable and buffered ranges the shell reports', () => {
    const shell = fakeShell();
    const v = new NativeVideo(shell.transport);
    v.src = 'a';
    expect(v.seekable.length).toBe(0);
    shell.send('time', 1, { t: 2, s: [0, 96.5], b: [0, 10, 20, 30] });
    expect(v.seekable.length).toBe(1);
    expect(v.seekable.end(0)).toBe(96.5);
    expect(v.buffered.length).toBe(2);
    expect(v.buffered.start(1)).toBe(20);
    v.src = 'b';
    expect(v.seekable.length).toBe(0);
  });
});

// A playlist the server is still writing: the console now and then starts it
// ~32 s before its end, or lands a seek back near where it was.
describe('NativeVideo seeks on a growing playlist', () => {
  const d = 922337203685.4775;
  const s = [0, 60];

  function started() {
    const shell = fakeShell();
    let ms = 0;
    const v = new NativeVideo(shell.transport, () => ms);
    v.src = 'a';
    shell.send('loadedmetadata', 1, { d, s });
    v.currentTime = 2.4;
    void v.play();
    const send = (ev: string, gen: number, t: number, extra: Partial<NativeEvent> = {}) => {
      ms += 250;
      shell.send(ev, gen, { d, s, t, ...extra });
    };
    return { shell, v, send, ops: () => shell.posted.map((c) => c.op) };
  }

  it('loads the stream again when its start seek was lost, without the page seeing it', () => {
    const { shell, v, send, ops } = started();
    const seen = recorder(v);
    send('state', 1, 30, { state: 'playing' });
    send('seeked', 1, 30.1);
    expect(last(shell.posted)).toEqual({ op: 'load', url: 'a', gen: 2, hdr: false, dv: false });
    expect(v.currentTime).toBe(2.4);
    expect(v.seeking).toBe(true);
    // The old one's late events, and the new one sitting paused.
    send('time', 1, 30.3);
    send('loadedmetadata', 2, 0);
    expect(ops().slice(-2)).toEqual(['seek', 'play']);
    expect(shell.posted[shell.posted.length - 2]).toEqual({ op: 'seek', t: 2.4 });
    send('state', 2, 0, { state: 'paused' });
    send('state', 2, 2.4, { state: 'playing' });
    send('seeked', 2, 2.5);
    send('time', 2, 2.8);
    expect(v.currentTime).toBe(2.8);
    expect(v.paused).toBe(false);
    expect(seen).toEqual(['playing', 'waiting', 'playing', 'seeked', 'timeupdate', 'timeupdate']);
  });

  it('takes a seek made meanwhile', () => {
    const { shell, v, send } = started();
    send('seeked', 1, 30.1);
    v.currentTime = 9;
    expect(last(shell.posted)?.op).toBe('load');
    send('loadedmetadata', 2, 0);
    expect(shell.posted[shell.posted.length - 2]).toEqual({ op: 'seek', t: 9 });
  });

  it('gives up after a few times', () => {
    const { v, send, ops } = started();
    for (let gen = 1; gen <= 6; gen++) {
      send('loadedmetadata', gen, 0);
      send('seeked', gen, 30.1);
    }
    expect(ops().filter((o) => o === 'load')).toHaveLength(3);
    expect(v.currentTime).toBeCloseTo(30.1);
  });

  it('catches one that jumps only once it plays, and one from the head', () => {
    const a = started();
    a.send('seeked', 1, 2.4);
    a.send('time', 1, 2.6);
    a.send('time', 1, 12.4);
    expect(last(a.shell.posted)?.op).toBe('load');

    const shell = fakeShell();
    const v = new NativeVideo(shell.transport, () => 0);
    v.src = 'a';
    shell.send('loadedmetadata', 1, { d, s: [0, 12] });
    void v.play();
    shell.send('time', 1, { d, s, t: 30 });
    shell.send('loadedmetadata', 2, { d, s });
    expect(shell.posted.slice(-3).map((c) => [c.op, c.t])).toEqual([['load', undefined], ['seek', HEAD_SEC], ['play', undefined]]);
  });

  it('leaves a seek that landed alone, and any on a file', () => {
    const { v, send, ops } = started();
    send('seeked', 1, 2.4);
    for (let t = 2.6; t < 20; t += 0.25) send('time', 1, t);
    v.currentTime = 40;
    // Still where it was, until the shell got there.
    send('time', 1, 20.2);
    send('seeked', 1, 41);
    for (let t = 41; t < 60; t += 0.25) send('time', 1, t);
    expect(ops().filter((o) => o === 'load')).toHaveLength(1);

    const shell = fakeShell();
    const f = new NativeVideo(shell.transport, () => 0);
    f.src = 'a';
    shell.send('loadedmetadata', 1, { d: 5400, s: [0, 5400] });
    f.currentTime = 10;
    shell.send('seeked', 1, { d: 5400, s: [0, 5400], t: 18 });
    expect(last(shell.posted)?.op).toBe('seek');
  });
});

// Speeds above 1× on a playlist the server is still writing: the console drops
// them, silently, when too little is listed ahead.
describe('NativeVideo speed', () => {
  const ENDLESS = 922337203685.4775;

  /** A stream playing on a console of the kind measured: it plays at the rate
   *  it was last given, dropping it (`dropBelow`) without telling. */
  function playing(o: { d?: number; lead: number; pace?: number; dropBelow?: number; need?: number }) {
    const shell = fakeShell();
    let ms = 0;
    const v = new NativeVideo(shell.transport, () => ms);
    if (o.need) v.speedLeadSec = o.need;
    v.src = 'a';
    let t = 0;
    let end = o.lead;
    let speed = 1;
    let seen = 0;
    const extra = () => ({ t, d: o.d ?? ENDLESS, s: [0, end] });
    shell.send('loadedmetadata', 1, extra());
    void v.play();
    shell.send('state', 1, { ...extra(), state: 'playing' });
    const rates = () => shell.posted.filter((c) => c.op === 'rate').map((c) => c.rate);
    /** Plays for `sec`, an event every 250 ms as the shell's clock. */
    const run = (sec: number) => {
      for (let i = 0; i < sec * 4; i++) {
        const given = rates();
        if (given.length > seen) {
          seen = given.length;
          speed = given[seen - 1] as number;
        }
        if (speed > 1 && end - t < (o.dropBelow ?? 0)) speed = 1;
        ms += 250;
        t += speed * 0.25;
        end += (o.pace ?? 1) * 0.25;
        shell.send('time', 1, extra());
      }
    };
    /** The shell has got to where the page seeked. */
    const seeked = () => {
      t = v.currentTime;
      shell.send('seeked', 1, extra());
    };
    const resume = () => {
      void v.play();
      shell.send('state', 1, { ...extra(), state: 'playing' });
    };
    return { v, rates, run, seeked, resume, speed: () => speed };
  }

  it('goes straight to the console for a file, at any speed', () => {
    const p = playing({ d: 5400, lead: 5400 });
    p.v.playbackRate = 2;
    expect(p.rates()).toEqual([2]);
    expect(p.v.rateHeld).toBe(false);
    p.v.playbackRate = 0.5;
    p.v.playbackRate = 1;
    expect(p.rates()).toEqual([2, 0.5, 1]);
  });

  it('has no slow speeds until a growing playlist is finished', () => {
    const shell = fakeShell();
    const v = new NativeVideo(shell.transport);
    v.src = 'a';
    expect(v.canPlaySlower).toBe(false);
    shell.send('loadedmetadata', 1, { d: ENDLESS, s: [0, 48] });
    expect(v.canPlaySlower).toBe(false);
    // The server wrote the end of it: the console knows its length now.
    shell.send('time', 1, { t: 36, d: 102, s: [0, 102] });
    expect(v.canPlaySlower).toBe(true);
  });

  it('waits until a growing playlist is really playing', () => {
    const p = playing({ lead: 60, pace: 2 });
    // As the page does it: right at loadedmetadata, with a seek on its way.
    p.v.currentTime = 2;
    p.v.playbackRate = 2;
    p.run(2);
    expect(p.rates()).toEqual([]);
    expect(p.v.rateHeld).toBe(true);
    p.seeked();
    expect(p.rates()).toEqual([]);
    p.run(1);
    expect(p.rates()).toEqual([2]);
    expect(p.v.rateHeld).toBe(false);
  });

  it('gives a paused stream its speed once it plays again', () => {
    const p = playing({ lead: 60, pace: 2 });
    p.run(2);
    p.v.pause();
    p.v.playbackRate = 1.5;
    p.run(2);
    expect(p.rates()).toEqual([]);
    p.resume();
    p.run(1);
    expect(p.rates()).toEqual([1.5]);
  });

  it('waits at 1× until enough of a growing playlist is listed', () => {
    const p = playing({ lead: 20, pace: 2, need: SPEED_LEAD_SEC.reencoded });
    p.run(1);
    p.v.playbackRate = 2;
    expect(p.v.playbackRate).toBe(2);
    expect(p.v.rateHeld).toBe(true);
    expect(p.rates()).toEqual([]);
    p.run(5);
    expect(p.rates()).toEqual([2]);
    expect(p.v.rateHeld).toBe(false);
  });

  it('plays slower with little listed: nothing runs out', () => {
    const p = playing({ lead: 8 });
    p.run(1);
    p.v.playbackRate = 0.5;
    expect(p.rates()).toEqual([0.5]);
    expect(p.v.rateHeld).toBe(false);
  });

  it('gives a dropped speed again, but not until clearly more is listed', () => {
    const p = playing({ lead: 52, pace: 1, dropBelow: 36 });
    p.run(1);
    p.v.playbackRate = 2;
    p.run(16);
    // Dropped with 36 s ahead: held, however long that stays so.
    p.run(8);
    expect(p.speed()).toBe(1);
    expect(p.v.rateHeld).toBe(true);
    p.run(30);
    expect(p.rates()).toEqual([2]);
    // The server gets further ahead at 1×: 15 s more than at the drop.
    const q = playing({ lead: 52, pace: 1.5, dropBelow: 50 });
    q.v.playbackRate = 2;
    q.run(20);
    expect(q.speed()).toBe(1);
    q.run(25);
    expect(q.rates()).toEqual([2, 2]);
    expect(q.speed()).toBe(2);
  });

  it('does not take a pause, a seek or a stall for a drop', () => {
    const p = playing({ lead: 200 });
    p.run(1);
    p.v.playbackRate = 2;
    p.run(3);
    p.v.pause();
    p.run(5);
    expect(p.rates()).toEqual([2]);
    p.resume();
    p.v.currentTime = 40;
    p.run(5);
    expect(p.rates()).toEqual([2]);
    expect(p.v.rateHeld).toBe(false);
  });

  it('starts a new source at 1×', () => {
    const p = playing({ d: 5400, lead: 5400 });
    p.v.playbackRate = 2;
    p.v.src = 'b';
    expect(p.v.playbackRate).toBe(1);
    expect(p.v.rateHeld).toBe(false);
  });
});

describe('onHomeNetwork', () => {
  it('is true for private, loopback and local names', () => {
    for (const o of ['http://10.0.0.66:7070', 'http://192.168.1.10', 'https://172.20.1.2', 'http://127.0.0.1:7070', 'http://localhost:7070', 'http://nas.local', 'http://truenas:7070', 'http://[fd12::1]:7070', 'http://[::1]']) {
      expect(onHomeNetwork(o), o).toBe(true);
    }
  });

  it('is false for the internet and for junk', () => {
    for (const o of ['https://onscreen.wolverscreen.com', 'https://8.8.8.8', 'http://172.32.0.1', 'http://[2001:db8::1]', 'not a url', '']) {
      expect(onHomeNetwork(o), o).toBe(false);
    }
  });
});

import { describe, expect, it } from 'vitest';
import type { LinkedServer, LinkOwnLibrary, LinksView, LinkTheirLibrary } from './api';
import { isInsideAddress, linkedFromText, linkProblem, linkStateLabel, linkTone, portState, sharesToSave, sharingState, webAddress, withWebAddress } from './linkedServers';

const link = (o: Partial<LinkedServer>) => ({ status: 'active', connected: false, ...o }) as LinkedServer;
const view = (o: Partial<LinksView>) =>
  ({
    settings: { enabled: true, accept: true, name: 'x', addresses: [], map_port: false, external_port: 0 },
    reachable: [], port: { checked: false, open: false }, ...o,
  }) as LinksView;

describe('sharesToSave', () => {
  const own = (o: Partial<LinkOwnLibrary & { blocked: string }>) =>
    ({ id: 'a', name: 'Films', type: 'movie', shared: true, max_rating: '', blocked_labels: [], direct_only: false, downloads: false, blocked: '', ...o }) as LinkOwnLibrary & { blocked: string };
  it('sends only ticked libraries, with the labels as typed now', () => {
    expect(sharesToSave([own({ max_rating: 'PG', blocked: ' Kids,, private ,KIDS', blocked_labels: ['old'] }), own({ id: 'b', shared: false }), own({ id: 'c', direct_only: true, downloads: true })]))
      .toEqual([
        { library_id: 'a', max_rating: 'PG', blocked_labels: ['kids', 'private'], direct_only: false, downloads: false },
        { library_id: 'c', max_rating: '', blocked_labels: [], direct_only: true, downloads: true },
      ]);
  });
});

describe('sharingState', () => {
  const theirs = (o: Partial<LinkTheirLibrary>) => ({ id: 'x', name: 'Films', type: 'movie', items: 2, ...o }) as LinkTheirLibrary;
  it('says how the copy is doing', () => {
    expect(sharingState(theirs({}))).toBe('2 titles');
    expect(sharingState(theirs({ library_id: 'l' }))).toMatch(/^Getting the list/);
    expect(sharingState(theirs({ library_id: 'l', synced_at: '2026-12-24T00:00:00Z' }))).toBe('2 titles');
    expect(sharingState(theirs({ library_id: 'l', state: 'failed' }))).toMatch(/didn't finish/);
    expect(sharingState(theirs({ library_id: 'l', state: 'withdrawn' }))).toMatch(/^Not shared any more/);
  });
});

describe('linkedFromText', () => {
  it('names the server and says when it is away', () => {
    expect(linkedFromText({ server: 'Kim', online: true })).toBe('From Kim');
    expect(linkedFromText({ server: 'Kim', online: false })).toMatch(/isn't reachable/);
    expect(linkedFromText({ server: 'Kim', online: true, state: 'withdrawn' })).toMatch(/doesn't share this/);
    expect(linkedFromText({ server: '', online: true })).toBe('From Unnamed server');
  });
});

describe('linkStateLabel and linkTone', () => {
  it('names each state', () => {
    expect(linkStateLabel(link({ connected: true }))).toBe('Connected');
    expect(linkStateLabel(link({}))).toBe('Not connected');
    expect(linkStateLabel(link({ status: 'awaiting_approval' }))).toBe('Wants to link');
    expect(linkStateLabel(link({ status: 'awaiting_peer' }))).toBe('Waiting for the other home');
    expect(linkStateLabel(link({ status: 'ended' }))).toBe('Ended by the other home');
  });
  it('is only green when nothing is wrong', () => {
    expect(linkTone(link({ connected: true }))).toBe('ok');
    expect(linkTone(link({ connected: true, problem: 'duplicate' }))).toBe('warn');
    expect(linkTone(link({}))).toBe('warn');
    expect(linkTone(link({ status: 'awaiting_approval' }))).toBe('warn');
    expect(linkTone(link({ status: 'ended' }))).toBe('off');
  });
});

describe('linkProblem', () => {
  it('stays quiet while waiting for approval, which looks like a refusal', () => {
    expect(linkProblem(link({ status: 'awaiting_peer', problem: 'refused' }))).toBe('');
    expect(linkProblem(link({ status: 'awaiting_peer', problem: 'unreachable' }))).not.toBe('');
  });
  it('says so when a live link is refused', () => {
    expect(linkProblem(link({ problem: 'refused' }))).toContain('ended');
  });
  it('warns about two copies even while connected', () => {
    expect(linkProblem(link({ connected: true, problem: 'duplicate' }))).toContain('Two copies');
    expect(linkProblem(link({ connected: true, problem: 'unreachable' }))).toBe('');
  });
});

describe('portState', () => {
  it('covers what an admin can run into', () => {
    expect(portState(view({ settings: { ...view({}).settings, accept: false } }))).toBe('off');
    expect(portState(view({ listen_error: 'in use' }))).toBe('failed');
    expect(portState(view({ port: { checked: true, open: true } }))).toBe('open');
    expect(portState(view({ port: { checked: true, open: false } }))).toBe('closed');
    expect(portState(view({ router: { external_ip: '100.72.1.9' } as LinksView['router'] }))).toBe('shared');
    expect(portState(view({ reachable: ['home.example.net:7369'] }))).toBe('unknown');
    expect(portState(view({}))).toBe('nowhere');
  });
  it('with a web address, the port and the router do not matter', () => {
    const web = { reachable: ['https://films.example.net'], router: { external_ip: '100.72.1.9' } as LinksView['router'], listen_error: 'in use' };
    expect(portState(view(web))).toBe('unknown');
    expect(portState(view({ ...web, port: { checked: true, open: true } }))).toBe('open');
    expect(portState(view({ ...web, port: { checked: true, open: false } }))).toBe('web_closed');
    const both = { ...web, reachable: ['home.example.net:7369', 'https://films.example.net'], listen_error: '' };
    expect(portState(view(both))).toBe('unknown');
    expect(portState(view({ ...both, port: { checked: true, open: false } }))).toBe('closed');
  });
  it('a test from outside beats what the router says', () => {
    expect(portState(view({ port: { checked: true, open: true }, router: { external_ip: '10.0.0.1' } as LinksView['router'] }))).toBe('open');
  });
});

describe('isInsideAddress', () => {
  it.each(['10.1.2.3', '172.16.0.1', '192.168.1.1', '100.64.0.1', '100.127.255.1', '127.0.0.1'])('%s', (ip) => expect(isInsideAddress(ip)).toBe(true));
  it.each(['100.63.0.1', '100.128.0.1', '172.32.0.1', '203.0.113.7', '2001:db8::1', '', undefined])('%s', (ip) => expect(isInsideAddress(ip)).toBe(false));
});

describe('webAddress', () => {
  it('is the one that was entered, or else where the page is open', () => {
    expect(webAddress(['home.example.net', 'https://films.example.net'], 'https://other.example.net')).toBe('https://films.example.net');
    expect(webAddress(['home.example.net'], 'https://films.example.net:8443')).toBe('https://films.example.net:8443');
  });
  it('is none when that only works at home, or is not encrypted', () => {
    for (const origin of ['http://films.example.net', 'https://nas', 'https://nas.local', 'https://10.0.0.5:7070', 'https://localhost:7070']) {
      expect(webAddress([], origin)).toBe('');
    }
  });
  it('is put with the others, and taken out again', () => {
    expect(withWebAddress(['home.example.net'], 'https://films.example.net', true)).toEqual(['https://films.example.net', 'home.example.net']);
    expect(withWebAddress(['https://old.example.net', 'home.example.net'], 'https://films.example.net', true)).toEqual(['https://films.example.net', 'home.example.net']);
    expect(withWebAddress(['https://films.example.net', 'home.example.net'], 'https://films.example.net', false)).toEqual(['home.example.net']);
  });
});

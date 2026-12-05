import { describe, expect, test } from 'bun:test';

import { BrowserBash } from './bash';
import {
  channelURL,
  joinURL,
  resolveBrowserChannel,
  serveBrowserSandbox,
  type SocketEvent,
  type WebSocketConstructor,
  type WebSocketLike,
} from './client';
import type { BrowserSandbox } from './protocol';

class FakeSocket implements WebSocketLike {
  static readonly OPEN = 1;
  static readonly CLOSED = 3;
  static instances: FakeSocket[] = [];

  readyState = 0;
  readonly url: string;
  readonly sent: string[] = [];
  readonly #listeners = new Map<string, Set<(event: SocketEvent) => void>>();

  constructor(url: string) {
    this.url = url;
    FakeSocket.instances.push(this);
  }

  addEventListener(
    type: 'open' | 'message' | 'close' | 'error',
    listener: (event: SocketEvent) => void,
  ): void {
    const set = this.#listeners.get(type) ?? new Set();
    set.add(listener);
    this.#listeners.set(type, set);
  }

  removeEventListener(type: string, listener: (event: SocketEvent) => void): void {
    this.#listeners.get(type)?.delete(listener);
  }

  send(data: string): void {
    if (this.readyState !== FakeSocket.OPEN) throw new Error('socket is not open');
    this.sent.push(data);
  }

  close(): void {
    if (this.readyState === FakeSocket.CLOSED) return;
    this.readyState = FakeSocket.CLOSED;
    this.#emit('close', {});
  }

  open(): void {
    this.readyState = FakeSocket.OPEN;
    this.#emit('open', {});
  }

  receive(data: unknown): void {
    this.#emit('message', { data });
  }

  #emit(type: string, event: SocketEvent): void {
    for (const listener of this.#listeners.get(type) ?? []) listener(event);
  }
}

const FakeWebSocket = FakeSocket as unknown as WebSocketConstructor;

function sandbox(channelUrl: string): BrowserSandbox {
  return {
    id: 's1',
    channel_url: channelUrl,
    access_token: 'tok',
  };
}

async function waitFor(check: () => boolean, timeoutMs = 5_000): Promise<void> {
  const start = Date.now();
  while (!check()) {
    if (Date.now() - start > timeoutMs) throw new Error('timed out waiting for condition');
    await Bun.sleep(5);
  }
}

describe('channelURL', () => {
  test('upgrades http to ws and carries the access token', () => {
    const url = channelURL(sandbox('http://127.0.0.1:8080/v1/browser/sandboxes/s1/channel'));
    expect(url.startsWith('ws://')).toBe(true);
    expect(new URL(url).searchParams.get('token')).toBe('tok');
  });

  test('upgrades https to wss', () => {
    const url = channelURL(sandbox('https://sandbox.example/v1/browser/sandboxes/s1/channel'));
    expect(url.startsWith('wss://')).toBe(true);
  });
});

describe('joinURL', () => {
  test('keeps a proxy path prefix', () => {
    expect(joinURL('https://api.example/gateway', 'v1/browser/sandboxes')).toBe(
      'https://api.example/gateway/v1/browser/sandboxes',
    );
    expect(joinURL('https://api.example/gateway/', '/v1/browser/sandboxes')).toBe(
      'https://api.example/gateway/v1/browser/sandboxes',
    );
  });
});

describe('resolveBrowserChannel', () => {
  test('resolves the relative channel path against the reachable base', () => {
    const resolved = resolveBrowserChannel('https://api.example/gateway', {
      id: 's1',
      access_token: 'tok',
    });

    expect(resolved.channel_url).toBe(
      'https://api.example/gateway/v1/browser/sandboxes/s1/channel',
    );
    expect(resolved.access_token).toBe('tok');
    expect(resolved.id).toBe('s1');
  });
});

describe('serveBrowserSandbox', () => {
  test('runs a command and sends the result back on the channel', async () => {
    FakeSocket.instances = [];
    const serving = serveBrowserSandbox(sandbox('http://cp/v1/browser/sandboxes/s1/channel'), {
      bash: new BrowserBash(),
      WebSocket: FakeWebSocket,
    });
    const socket = FakeSocket.instances[0];
    if (socket === undefined) throw new Error('socket not created');

    socket.open();
    socket.receive(JSON.stringify({ type: 'run', id: 1, command: 'echo hi' }));
    await waitFor(() => socket.sent.length === 1);

    const result = JSON.parse(socket.sent[0] ?? '{}') as {
      id: number;
      stdout: string;
      exit_code: number;
    };
    expect(result.id).toBe(1);
    expect(result.stdout).toBe('hi\n');
    expect(result.exit_code).toBe(0);

    socket.close();
    await serving;
  });

  test('cancels an in-flight command', async () => {
    FakeSocket.instances = [];
    const serving = serveBrowserSandbox(sandbox('http://cp/v1/browser/sandboxes/s1/channel'), {
      bash: new BrowserBash(),
      WebSocket: FakeWebSocket,
    });
    const socket = FakeSocket.instances[0];
    if (socket === undefined) throw new Error('socket not created');

    socket.open();
    const started = Date.now();
    socket.receive(JSON.stringify({ type: 'run', id: 1, command: 'sleep 5' }));
    await Bun.sleep(20);
    socket.receive(JSON.stringify({ type: 'cancel', id: 1 }));

    await waitFor(() => socket.sent.length === 1);
    const result = JSON.parse(socket.sent[0] ?? '{}') as { exit_code: number };
    expect(result.exit_code).toBe(124);
    expect(Date.now() - started).toBeLessThan(2_000);

    socket.close();
    await serving;
  });

  test('reports readiness once the channel opens', async () => {
    FakeSocket.instances = [];
    let opened = 0;
    const serving = serveBrowserSandbox(sandbox('http://cp/v1/browser/sandboxes/s1/channel'), {
      bash: new BrowserBash(),
      WebSocket: FakeWebSocket,
      onOpen: () => {
        opened += 1;
      },
    });
    const socket = FakeSocket.instances[0];
    if (socket === undefined) throw new Error('socket not created');

    socket.open();
    expect(opened).toBe(1);

    socket.close();
    await serving;
  });
});

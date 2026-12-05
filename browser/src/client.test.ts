import { beforeEach, describe, expect, test } from 'bun:test';

import { BrowserBash } from './bash';
import type { Runner, RunOptions, RunOutcome } from './bash';
import {
  serveBrowserSandbox,
  type ServeOptions,
  type SocketEvent,
  type WebSocketConstructor,
  type WebSocketLike,
} from './client';
import { closeSandbox } from './sandbox';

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

  run(id: string, command: string): void {
    this.#emit('message', { data: JSON.stringify({ id, request: { command } }) });
  }

  cancel(id: string): void {
    this.#emit('message', { data: JSON.stringify({ id, cancel: true }) });
  }

  #emit(type: string, event: SocketEvent): void {
    for (const listener of this.#listeners.get(type) ?? []) listener(event);
  }
}

const FakeWebSocket = FakeSocket as unknown as WebSocketConstructor;
const TOKEN = 'tok';

function serve(id: string, options: Partial<ServeOptions> = {}): Promise<void> {
  return serveBrowserSandbox(id, `http://cp/channels/${id}`, TOKEN, {
    bash: new BrowserBash(),
    WebSocket: FakeWebSocket,
    ...options,
  });
}

function lastSocket(): FakeSocket {
  const socket = FakeSocket.instances[FakeSocket.instances.length - 1];
  if (socket === undefined) throw new Error('socket not created');
  return socket;
}

async function waitFor(check: () => boolean, timeoutMs = 5_000): Promise<void> {
  const start = Date.now();
  while (!check()) {
    if (Date.now() - start > timeoutMs) throw new Error('timed out waiting for condition');
    await Bun.sleep(5);
  }
}

function results(
  socket: FakeSocket,
): { id: string; result: { stdout: string; exit_code: number } }[] {
  return socket.sent.map((frame) => JSON.parse(frame));
}

class CountingBash implements Runner {
  readonly #bash = new BrowserBash();
  runs = 0;

  run(command: string, options?: RunOptions): Promise<RunOutcome> {
    this.runs += 1;
    return this.#bash.run(command, options);
  }
}

beforeEach(() => {
  FakeSocket.instances = [];
  closeSandbox('reconnect');
  closeSandbox('dedupe');
  closeSandbox('cancel');
  closeSandbox('open');
  closeSandbox('timeout');
});

describe('serveBrowserSandbox', () => {
  test('a dial carries the sandbox token, and the caller token when there is one', async () => {
    const serving = serve('one', { authToken: 'jwt' });
    const withAuth = lastSocket();

    // A browser cannot put a header on a socket, so both tokens name the request in the only place it has: the edge in
    // front of the API wants the tab's own token as well as the sandbox one.
    expect(withAuth.url).toBe('ws://cp/channels/one?token=tok&access_token=jwt');
    const plain = serve('plain');
    expect(lastSocket().url).toBe('ws://cp/channels/plain?token=tok');

    // Each dial ends when its own socket does: closing the last one leaves the first waiting forever.
    lastSocket().close();
    withAuth.close();
    await serving;
    await plain;
  });

  test('runs a command and sends the result back on the channel', async () => {
    const serving = serve('one');
    const socket = lastSocket();
    expect(socket.url).toBe('ws://cp/channels/one?token=tok');

    socket.open();
    socket.run('1', 'echo hi');
    await waitFor(() => socket.sent.length === 1);

    expect(results(socket)[0]).toMatchObject({ id: '1', result: { stdout: 'hi\n', exit_code: 0 } });

    socket.close();
    await serving;
  });

  test('cancels an in-flight command', async () => {
    const serving = serve('cancel');
    const socket = lastSocket();

    socket.open();
    const started = Date.now();
    socket.run('1', 'sleep 5');
    await Bun.sleep(20);
    socket.cancel('1');

    await waitFor(() => socket.sent.length === 1);
    expect(results(socket)[0]?.result.exit_code).toBe(124);
    expect(Date.now() - started).toBeLessThan(2_000);

    socket.close();
    await serving;
  });

  test('reports readiness once the channel opens', async () => {
    let opened = 0;
    const serving = serve('open', {
      onOpen: () => {
        opened += 1;
      },
    });
    const socket = lastSocket();

    socket.open();
    expect(opened).toBe(1);

    socket.close();
    await serving;
  });
});

describe('the sandbox outlives its channel', () => {
  test('a reconnect keeps the files and the environment', async () => {
    const first = serve('reconnect');
    const firstSocket = lastSocket();
    firstSocket.open();
    firstSocket.run('1', 'mkdir -p /tmp/work && cd /tmp/work && export GREETING=hi');
    await waitFor(() => firstSocket.sent.length === 1);
    firstSocket.close();
    await first;

    const second = serve('reconnect');
    const secondSocket = lastSocket();
    secondSocket.open();
    secondSocket.run('2', 'pwd; echo $GREETING');
    await waitFor(() => secondSocket.sent.length === 1);

    expect(results(secondSocket)[0]?.result.stdout).toBe('/tmp/work\nhi\n');

    secondSocket.close();
    await second;
  });

  test('the same run delivered to two sockets executes once', async () => {
    const bash = new CountingBash();
    const first = serve('dedupe', { bash });
    const firstSocket = lastSocket();
    firstSocket.open();

    const second = serve('dedupe');
    const secondSocket = lastSocket();
    secondSocket.open();

    firstSocket.run('7', 'echo once');
    secondSocket.run('7', 'echo once');
    await waitFor(() => firstSocket.sent.length + secondSocket.sent.length === 1);
    await Bun.sleep(20);

    expect(bash.runs).toBe(1);
    expect(firstSocket.sent.length + secondSocket.sent.length).toBe(1);

    firstSocket.close();
    secondSocket.close();
    await Promise.all([first, second]);
  });

  test('a cancel reaches the sandbox from another socket', async () => {
    const first = serve('cancel', {});
    const firstSocket = lastSocket();
    firstSocket.open();
    const started = Date.now();
    firstSocket.run('1', 'sleep 5');
    await Bun.sleep(20);
    firstSocket.close();
    await first;

    const second = serve('cancel');
    const secondSocket = lastSocket();
    secondSocket.open();
    secondSocket.cancel('1');
    secondSocket.run('2', 'echo after');

    await waitFor(() => secondSocket.sent.length === 1);
    expect(results(secondSocket)[0]).toMatchObject({
      id: '2',
      result: { stdout: 'after\n', exit_code: 0 },
    });
    expect(Date.now() - started).toBeLessThan(2_000);

    secondSocket.close();
    await second;
  });
});

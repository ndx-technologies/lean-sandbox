import type { Runner } from './bash';
import { sandbox } from './sandbox';
import type { BrowserResult, BrowserRun, Frame, BrowserSandboxID } from './protocol';

export type SocketEvent = { data?: unknown };

export type WebSocketLike = {
  readonly readyState: number;
  send(data: string): void;
  close(): void;
  addEventListener(
    type: 'open' | 'message' | 'close' | 'error',
    listener: (event: SocketEvent) => void,
  ): void;
  removeEventListener(type: string, listener: (event: SocketEvent) => void): void;
};

export type WebSocketConstructor = {
  new(url: string): WebSocketLike;
  readonly OPEN: number;
};

export type ServeOptions = {
  bash: Runner;
  authToken?: string;
  params?: Record<string, string>;
  log?: (message: string) => void;
  signal?: AbortSignal;
  WebSocket?: WebSocketConstructor;
  onOpen?: () => void;
};

export function serveBrowserSandbox(
  sandboxID: BrowserSandboxID,
  url: string,
  accessToken: string,
  options: ServeOptions,
): Promise<void> {
  const WebSocketImpl = options.WebSocket ?? (WebSocket as unknown as WebSocketConstructor);
  const vm = sandbox(sandboxID, options.bash);
  const log = options.log ?? (() => { });
  const wsURL = new URL(url);
  if (wsURL.protocol === 'https:') wsURL.protocol = 'wss:';
  else if (wsURL.protocol === 'http:') wsURL.protocol = 'ws:';
  wsURL.searchParams.set('token', accessToken);
  if (options.authToken !== undefined && options.authToken !== '') {
    wsURL.searchParams.set('access_token', options.authToken);
  }
  for (const [name, value] of Object.entries(options.params ?? {})) {
    wsURL.searchParams.set(name, value);
  }
  const socket = new WebSocketImpl(wsURL.toString());

  const send = (id: string, result: BrowserResult): void => {
    if (socket.readyState !== WebSocketImpl.OPEN) return;
    const frame: Frame = { id, result };
    socket.send(JSON.stringify(frame));
  };

  const runOne = async (id: string, event: BrowserRun, signal: AbortSignal): Promise<void> => {
    const started = Date.now();
    const outcome = await vm.bash.run(event.command ?? '', {
      maxStdout: event.max_stdout,
      maxStderr: event.max_stderr,
      timeoutMs: event.timeout_ms,
      signal,
    });
    vm.controllers.delete(id);
    send(id, {
      stdout: outcome.stdout,
      stderr: outcome.stderr,
      exit_code: outcome.exitCode,
      ...(outcome.stdoutPath === undefined ? {} : { stdout_path: outcome.stdoutPath }),
      ...(outcome.stderrPath === undefined ? {} : { stderr_path: outcome.stderrPath }),
    });
    log(`run ${id} exit=${outcome.exitCode} ${Date.now() - started}ms`);
  };

  return new Promise<void>((resolve, reject) => {
    let settled = false;

    const finish = (error?: Error): void => {
      if (settled) return;
      settled = true;
      options.signal?.removeEventListener('abort', onAbort);
      if (error === undefined) resolve();
      else reject(error);
    };
    const onAbort = (): void => {
      socket.close();
      finish();
    };

    socket.addEventListener('open', () => {
      log('channel open');
      options.onOpen?.();
    });
    socket.addEventListener('message', (message) => {
      const frame = parseFrame(message.data);
      if (frame === null) {
        log('ignoring malformed frame');
        return;
      }
      if (frame.cancel === true) {
        vm.controllers.get(frame.id)?.abort();
        return;
      }
      const event = frame.request;
      if (event === undefined) return;

      // Another socket of this sandbox may have delivered the same run.
      const id = frame.id;
      if (!vm.seen.add(id)) return;

      const controller = new AbortController();
      vm.controllers.set(id, controller);
      vm.chain = vm.chain
        .then(() => runOne(id, event, controller.signal))
        .catch((error: unknown) => log(`run failed: ${errorMessage(error)}`));
    });
    socket.addEventListener('close', () => {
      log('channel closed');
      finish();
    });
    socket.addEventListener('error', () => {
      finish(new Error('browser sandbox: websocket error'));
    });

    if (options.signal !== undefined) {
      if (options.signal.aborted) onAbort();
      else options.signal.addEventListener('abort', onAbort);
    }
  });
}

function parseFrame(data: unknown): Frame | null {
  if (typeof data !== 'string') return null;
  let value: unknown;
  try {
    value = JSON.parse(data);
  } catch {
    return null;
  }
  if (typeof value !== 'object' || value === null) return null;
  const id = (value as { id?: unknown }).id;
  if (typeof id !== 'string' || id === '') return null;

  const frame = value as Frame;
  if (frame.cancel === true) return { id, cancel: true };
  if (typeof frame.request !== 'object' || frame.request === null) return null;
  return { id, request: frame.request };
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

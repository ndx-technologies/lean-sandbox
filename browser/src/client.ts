import { BrowserBash } from './bash';
import type { Runner } from './bash';
import type {
  BrowserChannel,
  BrowserEvent,
  BrowserResult,
  BrowserRunID,
  BrowserSandbox,
  BrowserSandboxID,
} from './protocol';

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
  new (url: string): WebSocketLike;
  readonly OPEN: number;
};

export type ServeOptions = {
  bash?: Runner;
  log?: (message: string) => void;
  signal?: AbortSignal;
  WebSocket?: WebSocketConstructor;
  onOpen?: () => void;
};

export function resolveBrowserChannel(baseURL: string, channel: BrowserChannel): BrowserSandbox {
  return { ...channel, channel_url: joinURL(baseURL, channelRoute(channel.id)) };
}

function channelRoute(id: BrowserSandboxID): string {
  return `v1/browser/sandboxes/${encodeURIComponent(id)}/channel`;
}

export function serveBrowserSandbox(
  channel: Pick<BrowserSandbox, 'channel_url' | 'access_token'>,
  options: ServeOptions = {},
): Promise<void> {
  const WebSocketImpl = options.WebSocket ?? (WebSocket as unknown as WebSocketConstructor);
  const bash = options.bash ?? new BrowserBash();
  const log = options.log ?? (() => {});
  const socket = new WebSocketImpl(channelURL(channel));

  const controllers = new Map<BrowserRunID, AbortController>();
  let chain: Promise<void> = Promise.resolve();

  const send = (result: BrowserResult): void => {
    if (socket.readyState === WebSocketImpl.OPEN) socket.send(JSON.stringify(result));
  };

  const runOne = async (
    id: BrowserRunID,
    event: BrowserEvent,
    signal: AbortSignal,
  ): Promise<void> => {
    const started = Date.now();
    const outcome = await bash.run(event.command ?? '', {
      maxStdout: event.max_stdout,
      maxStderr: event.max_stderr,
      timeoutMs: event.timeout_ms,
      signal,
    });
    controllers.delete(id);
    send({
      id,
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
      for (const controller of controllers.values()) controller.abort();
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
      const event = parseEvent(message.data);
      if (event === null) {
        log('ignoring malformed frame');
        return;
      }
      if (event.type === 'cancel') {
        if (event.id !== undefined) controllers.get(event.id)?.abort();
        return;
      }
      if (event.type !== 'run' || event.id === undefined) return;

      const id = event.id;
      const controller = new AbortController();
      controllers.set(id, controller);
      chain = chain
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

export function channelURL(channel: Pick<BrowserSandbox, 'channel_url' | 'access_token'>): string {
  const url = new URL(channel.channel_url);
  if (url.protocol === 'https:') url.protocol = 'wss:';
  else if (url.protocol === 'http:') url.protocol = 'ws:';
  url.searchParams.set('token', channel.access_token);
  return url.toString();
}

export function joinURL(base: string, path: string): string {
  const normalized = base.endsWith('/') ? base : `${base}/`;
  return new URL(path.replace(/^\/+/, ''), normalized).toString();
}

function parseEvent(data: unknown): BrowserEvent | null {
  if (typeof data !== 'string') return null;
  let value: unknown;
  try {
    value = JSON.parse(data);
  } catch {
    return null;
  }
  if (typeof value !== 'object' || value === null) return null;
  const type = (value as { type?: unknown }).type;
  if (type !== 'run' && type !== 'cancel') return null;
  return value as BrowserEvent;
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

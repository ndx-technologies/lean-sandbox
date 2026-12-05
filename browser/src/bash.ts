import { Bash, type CustomCommand } from 'just-bash';

export const DEFAULT_TIMEOUT_MS = 10 * 60_000;

const SPILL_DIR = '/tmp/lean-sandbox-runs';

const NEVER_PERSIST = new Set(['PS1', 'PS2', 'PS3', 'PS4', 'PROMPT_COMMAND', '_', 'SHLVL', '?']);

const IDENTIFIER = /^[A-Za-z_][A-Za-z0-9_]*$/;

export type BrowserBashOptions = {
  env?: Record<string, string>;
  cwd?: string;
  // Commands the host registers beside the shell's own: what a sandbox offers beyond a plain bash.
  commands?: CustomCommand[];
};

export type RunOptions = {
  maxStdout?: number;
  maxStderr?: number;
  timeoutMs?: number;
  signal?: AbortSignal;
};

export type RunOutcome = {
  stdout: string;
  stderr: string;
  exitCode: number;
  stdoutPath?: string;
  stderrPath?: string;
};

export type Runner = {
  run(command: string, options?: RunOptions): Promise<RunOutcome>;
};

type Stream = {
  text: string;
  path?: string;
};

export class BrowserBash implements Runner {
  readonly #bash: Bash;
  #env: Record<string, string>;
  #cwd: string;

  constructor(options: BrowserBashOptions = {}) {
    this.#bash = new Bash({ env: options.env, cwd: options.cwd, customCommands: options.commands });
    this.#env = { ...options.env };
    this.#cwd = options.cwd ?? '/home/user';
  }

  get cwd(): string {
    return this.#cwd;
  }

  get env(): Readonly<Record<string, string>> {
    return this.#env;
  }

  async run(command: string, options: RunOptions = {}): Promise<RunOutcome> {
    const timeoutMs =
      options.timeoutMs !== undefined && options.timeoutMs > 0
        ? options.timeoutMs
        : DEFAULT_TIMEOUT_MS;
    const signal = composeSignal(options.signal, timeoutMs);

    let result: Awaited<ReturnType<Bash['exec']>>;
    try {
      result = await this.#bash.exec(command, { env: this.#env, cwd: this.#cwd, signal });
    } catch (error) {
      return {
        stdout: '',
        stderr: `browser-sandbox: ${errorMessage(error)}\n`,
        exitCode: 1,
      };
    }

    this.#remember(result.env);
    const stdout = await this.#capture('stdout', result.stdout, options.maxStdout);
    const stderr = await this.#capture('stderr', result.stderr, options.maxStderr);
    return {
      stdout: stdout.text,
      stderr: stderr.text,
      exitCode: result.exitCode,
      ...(stdout.path === undefined ? {} : { stdoutPath: stdout.path }),
      ...(stderr.path === undefined ? {} : { stderrPath: stderr.path }),
    };
  }

  #remember(env: Record<string, string>): void {
    const next: Record<string, string> = {};
    for (const [key, value] of Object.entries(env)) {
      if (IDENTIFIER.test(key) && !NEVER_PERSIST.has(key)) next[key] = value;
    }
    this.#env = next;
    const pwd = env['PWD'];
    if (pwd !== undefined && pwd !== '') this.#cwd = pwd;
  }

  async #capture(kind: 'stdout' | 'stderr', text: string, max?: number): Promise<Stream> {
    if (max === undefined || max <= 0) return { text };
    const size = new TextEncoder().encode(text).length;
    if (size <= max) return { text };

    const path = `${SPILL_DIR}/${kind}-${crypto.randomUUID()}.log`;
    try {
      await this.#bash.writeFile(path, text);
    } catch {
      return {
        text: `Output size (${size}) exceeds max size (${max}); output could not be stored in the sandbox\n`,
      };
    }
    return {
      text: `Output size (${size}) exceeds max size (${max}); output is written to: ${path}\n`,
      path,
    };
  }
}

function composeSignal(signal: AbortSignal | undefined, timeoutMs: number): AbortSignal {
  const timeout = AbortSignal.timeout(timeoutMs);
  return signal === undefined ? timeout : AbortSignal.any([signal, timeout]);
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

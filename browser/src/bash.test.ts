import { describe, expect, test } from 'bun:test';

import { defineCommand } from 'just-bash';

import { BrowserBash, DEFAULT_TIMEOUT_MS } from './bash';

describe('BrowserBash', () => {
  test('persists exported variables and the working directory across runs', async () => {
    const bash = new BrowserBash();
    expect(DEFAULT_TIMEOUT_MS).toBeGreaterThan(0);

    const first = await bash.run('mkdir -p /tmp/work && cd /tmp/work && export GREETING=hello');
    expect(first.exitCode).toBe(0);

    const second = await bash.run('pwd; echo "$GREETING"');
    expect(second.stdout).toBe('/tmp/work\nhello\n');
    expect(bash.cwd).toBe('/tmp/work');
  });

  test('shares the virtual filesystem across runs', async () => {
    const bash = new BrowserBash();
    await bash.run('echo payload > note.txt');
    const read = await bash.run('cat note.txt');
    expect(read.stdout).toBe('payload\n');
  });

  test('returns exit codes and stderr', async () => {
    const bash = new BrowserBash();
    const result = await bash.run('echo oops >&2; exit 7');
    expect(result.exitCode).toBe(7);
    expect(result.stderr).toBe('oops\n');
  });

  test('registers curl only when network is configured', async () => {
    const off = new BrowserBash();
    const absent = await off.run('command -v curl');
    expect(absent.exitCode).toBe(1);

    const on = new BrowserBash({ network: { dangerouslyAllowFullInternetAccess: true } });
    const present = await on.run('command -v curl');
    expect(present.exitCode).toBe(0);
    expect(present.stdout).toBe('/usr/bin/curl\n');
  });

  test('full network access lets curl reach a host', async () => {
    const server = Bun.serve({ port: 0, fetch: () => new Response('hello from net\n') });
    try {
      const bash = new BrowserBash({
        network: { dangerouslyAllowFullInternetAccess: true, denyPrivateRanges: false },
      });
      const result = await bash.run(`curl -sS http://127.0.0.1:${server.port}/`);

      expect(result.exitCode).toBe(0);
      expect(result.stdout).toBe('hello from net\n');
    } finally {
      server.stop(true);
    }
  });

  test('spills output past the cap to a readable file', async () => {
    const bash = new BrowserBash();
    const result = await bash.run('seq 1 1000', { maxStdout: 100 });

    expect(result.stdoutPath).toBeDefined();
    expect(result.stdout).toContain('exceeds max size');

    const count = await bash.run(`wc -l < ${result.stdoutPath ?? ''}`);
    expect(count.stdout.trim()).toBe('1000');
  });

  test('aborts a long command on timeout', async () => {
    const bash = new BrowserBash();
    const started = Date.now();
    const result = await bash.run('sleep 5; echo done', { timeoutMs: 50 });

    expect(result.exitCode).toBe(124);
    expect(result.stdout).toBe('');
    expect(Date.now() - started).toBeLessThan(2_000);
  });

  test('does not carry shell-managed variables into the next run', async () => {
    const bash = new BrowserBash({ env: { KEEP: 'yes' } });
    await bash.run('export KEPT=1');
    const result = await bash.run('echo "KEEP=$KEEP KEPT=$KEPT SHLVL=${SHLVL:-}"');
    expect(result.stdout).toBe('KEEP=yes KEPT=1 SHLVL=\n');
    expect(bash.env['PS1']).toBeUndefined();
  });
});

// A host registers what the sandbox offers beyond bash: the shell runs it like any other command, pipes its output,
// and its exit code comes back through the same run as the built-ins'.
describe('custom commands', () => {
  test('runs a command the host registered', async () => {
    const page = defineCommand('page', async (args) => ({
      stdout: `asked the page: ${args.join(' ')}\n`,
      stderr: '',
      exitCode: 0,
    }));
    const bash = new BrowserBash({ customCommands: [page] });

    const outcome = await bash.run('page milk | cat');

    expect(outcome.exitCode).toBe(0);
    expect(outcome.stdout).toBe('asked the page: milk\n');
  });
});

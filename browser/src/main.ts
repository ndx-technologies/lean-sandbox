#!/usr/bin/env bun
import { parseArgs } from 'node:util';

import { BrowserBash } from './bash';
import { serveBrowserSandbox } from './client';

const USAGE = `usage: bun run src/main.ts --sandbox-id ID --channel-url URL[,URL...] --access-token TOKEN [--reconnect-ms MS] [--verbose]

Joins a browser sandbox channel that a trusted backend created and hands to
this client, and executes the commands it receives with the bash session of
that sandbox id until the channel closes. The session outlives a channel, so a
reconnect keeps the files and environment of the one before it: the client
reconnects after a dropped channel, cycling through the URLs it was handed. The
access token is an ephemeral per-sandbox JWT; no control plane API key is
involved. Prints {"status":"connected"} for every channel it opens.`;

async function main(): Promise<void> {
  const { values } = parseArgs({
    args: Bun.argv.slice(2),
    options: {
      'sandbox-id': { type: 'string' },
      'channel-url': { type: 'string' },
      'access-token': { type: 'string' },
      'reconnect-ms': { type: 'string', default: '500' },
      verbose: { type: 'boolean', default: false },
      help: { type: 'boolean', short: 'h', default: false },
    },
    allowPositionals: false,
  });

  if (values.help) {
    process.stdout.write(`${USAGE}\n`);
    return;
  }

  const sandboxID = values['sandbox-id'] ?? process.env['SANDBOX_ID'];
  const channelURLs = (values['channel-url'] ?? process.env['CHANNEL_URL'] ?? '')
    .split(',')
    .map((url) => url.trim())
    .filter((url) => url !== '');
  const accessToken = values['access-token'] ?? process.env['ACCESS_TOKEN'];
  const reconnectMS = Number(values['reconnect-ms'] ?? '500');
  if (sandboxID === undefined || sandboxID === '') {
    throw new Error('--sandbox-id or SANDBOX_ID is required');
  }
  if (channelURLs.length === 0) {
    throw new Error('--channel-url or CHANNEL_URL is required');
  }
  if (!Number.isFinite(reconnectMS) || reconnectMS < 0) {
    throw new Error('--reconnect-ms must be a number of milliseconds');
  }
  if (accessToken === undefined || accessToken === '') {
    throw new Error('--access-token or ACCESS_TOKEN is required');
  }

  const log = values.verbose
    ? (message: string) => process.stderr.write(`[browser-sandbox] ${message}\n`)
    : undefined;

  const stop = new AbortController();
  const onSignal = (): void => stop.abort();
  process.on('SIGINT', onSignal);
  process.on('SIGTERM', onSignal);

  try {
    for (let attempt = 0; !stop.signal.aborted; attempt += 1) {
      const channelURL = channelURLs[attempt % channelURLs.length];
      if (channelURL === undefined) break;
      try {
        await serveBrowserSandbox(sandboxID, channelURL, accessToken, {
          bash: new BrowserBash(),
          ...(log === undefined ? {} : { log }),
          signal: stop.signal,
          onOpen: () => process.stdout.write('{"status":"connected"}\n'),
        });
      } catch (error: unknown) {
        if (stop.signal.aborted) break;
        log?.(`channel failed: ${error instanceof Error ? error.message : String(error)}`);
      }
      if (stop.signal.aborted) break;
      await Bun.sleep(reconnectMS);
    }
  } finally {
    process.off('SIGINT', onSignal);
    process.off('SIGTERM', onSignal);
  }
}

main().catch((error: unknown) => {
  process.stderr.write(
    `browser-sandbox: ${error instanceof Error ? error.message : String(error)}\n`,
  );
  process.exit(1);
});

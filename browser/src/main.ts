#!/usr/bin/env bun
import { parseArgs } from 'node:util';

import { serveBrowserSandbox } from './client';

const USAGE = `usage: bun run src/main.ts --channel-url URL --access-token TOKEN [--verbose]

Joins a browser sandbox channel that a trusted backend created, and
executes the commands it receives with just-bash until the channel closes.
The access token is an ephemeral per-sandbox JWT; no control plane API key is
involved. Prints {"status":"connected"} once the channel is open.`;

async function main(): Promise<void> {
  const { values } = parseArgs({
    args: Bun.argv.slice(2),
    options: {
      'channel-url': { type: 'string' },
      'access-token': { type: 'string' },
      verbose: { type: 'boolean', default: false },
      help: { type: 'boolean', short: 'h', default: false },
    },
    allowPositionals: false,
  });

  if (values.help) {
    process.stdout.write(`${USAGE}\n`);
    return;
  }

  const channelURL = values['channel-url'] ?? process.env['CHANNEL_URL'];
  const accessToken = values['access-token'] ?? process.env['ACCESS_TOKEN'];
  if (channelURL === undefined || channelURL === '') {
    throw new Error('--channel-url or CHANNEL_URL is required');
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
    await serveBrowserSandbox(
      { channel_url: channelURL, access_token: accessToken },
      {
        ...(log === undefined ? {} : { log }),
        signal: stop.signal,
        onOpen: () => process.stdout.write('{"status":"connected"}\n'),
      },
    );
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

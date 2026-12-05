import { BrowserBash } from './bash';
import type { Runner } from './bash';
import type { BrowserSandboxID } from './protocol';

const SEEN_RUNS = 1024;

class RunIDs {
  readonly #ids = new Set<string>();
  readonly #order: string[] = [];

  add(id: string): boolean {
    if (this.#ids.has(id)) return false;

    this.#ids.add(id);
    this.#order.push(id);
    if (this.#order.length > SEEN_RUNS) {
      const oldest = this.#order.shift();
      if (oldest !== undefined) this.#ids.delete(oldest);
    }
    return true;
  }
}

export type Sandbox = {
  readonly id: BrowserSandboxID;
  readonly bash: Runner;
  readonly seen: RunIDs;
  readonly controllers: Map<string, AbortController>;
  chain: Promise<void>;
};

const sandboxes = new Map<BrowserSandboxID, Sandbox>();

export function sandbox(id: BrowserSandboxID, bash?: Runner): Sandbox {
  const known = sandboxes.get(id);
  if (known !== undefined) return known;

  const created: Sandbox = {
    id,
    bash: bash ?? new BrowserBash(),
    seen: new RunIDs(),
    controllers: new Map(),
    chain: Promise.resolve(),
  };
  sandboxes.set(id, created);
  return created;
}

export function closeSandbox(id: BrowserSandboxID): void {
  const known = sandboxes.get(id);
  if (known === undefined) return;

  for (const controller of known.controllers.values()) controller.abort();
  sandboxes.delete(id);
}

export type BrowserSandboxID = string;

export type BrowserRunID = number;

export type BrowserEventType = 'run' | 'cancel';

export type BrowserEvent = {
  type: BrowserEventType;
  id?: BrowserRunID;
  command?: string;
  max_stdout?: number;
  max_stderr?: number;
  timeout_ms?: number;
};

export type BrowserResult = {
  id: BrowserRunID;
  stdout: string;
  stderr: string;
  exit_code: number;
  stdout_path?: string;
  stderr_path?: string;
};

export type BrowserChannel = {
  id: BrowserSandboxID;
  access_token: string;
};

export type BrowserSandbox = BrowserChannel & {
  channel_url: string;
};

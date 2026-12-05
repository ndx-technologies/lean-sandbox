export type BrowserSandboxID = string;

export type BrowserRun = {
  command?: string;
  max_stdout?: number;
  max_stderr?: number;
  timeout_ms?: number;
};

export type BrowserResult = {
  stdout: string;
  stderr: string;
  exit_code: number;
  stdout_path?: string;
  stderr_path?: string;
};

export type Frame = {
  id: string;
  request?: BrowserRun;
  result?: BrowserResult;
  cancel?: boolean;
};

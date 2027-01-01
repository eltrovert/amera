import { spawn } from 'node:child_process';
import { createHash } from 'node:crypto';
import { existsSync } from 'node:fs';
import { homedir } from 'node:os';
import { delimiter, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import type { PluginAPI } from '@ampcode/plugin';

export const description = "Memory shared by all of the owner's machines and tools, through the amera CLI";

type Message = { role?: string; id?: string; content?: unknown };
type ToolCall = { tool: string; input: Record<string, unknown> };
type ToolResult = { status?: string; output?: string; error?: string };

// Memory that came out of amera must not go back in as a turn's own work.
const OWN_TOOLS = new Set(['amera_search', 'amera_get', 'amera_store']);

const clip = (v: unknown, n: number): string => {
  const s = typeof v === 'string' ? v : (JSON.stringify(v) ?? '');
  return s.length > n ? `${s.slice(0, n)}...` : s;
};

// Amp ends a message from another thread with this line. No event field says who sent a message.
const FROM_THREAD = /this message was sent by Amp thread `T-[0-9a-f-]{36}`, not directly by the user/;

const sha256 = (s: string): string => createHash('sha256').update(s).digest('hex');

const slashes = (p: string): string => p.replace(/\\/g, '/');

const rel = (p: string, root: string): string => {
  const base = `${slashes(root)}/`;
  return root && slashes(p).startsWith(base) ? slashes(p).slice(base.length) : p;
};

const lastLine = (s: string): string => s.trim().slice(0, 300);

const textOf = (m: Message): string => {
  if (typeof m.content === 'string') return m.content.trim();
  if (!Array.isArray(m.content)) return '';
  return m.content
    .filter((b): b is { type: string; text: string } => !!b && typeof b === 'object' && (b as { type?: unknown }).type === 'text')
    .map((b) => b.text)
    .join('\n')
    .trim();
};

// Argument array, never a shell string. Free text goes after -- so a leading dash is not a flag
// (Go's flag package stops parsing at --).
function run(bin: string, args: string[], opts: { cwd?: string; timeout: number; input?: string }): Promise<{ stdout: string; stderr: string; code: number | null }> {
  return new Promise((resolve, reject) => {
    const child = spawn(bin, args, { cwd: opts.cwd, stdio: ['pipe', 'pipe', 'pipe'], windowsHide: true });
    child.stdout.setEncoding('utf8');
    child.stderr.setEncoding('utf8');
    let stdout = '';
    let stderr = '';
    const timer = setTimeout(() => {
      child.kill();
      reject(new Error(`amera ${args[0] ?? ''} timed out`));
    }, opts.timeout);
    child.stdout.on('data', (d: string) => { stdout += d; });
    child.stderr.on('data', (d: string) => { stderr += d; });
    child.on('error', (e) => { clearTimeout(timer); reject(e); });
    child.on('close', (code) => { clearTimeout(timer); resolve({ stdout, stderr, code }); });
    // The process may exit before it reads stdin; a broken pipe is not a failure.
    child.stdin.on('error', () => {});
    child.stdin.end(opts.input ?? '');
  });
}

export default async function (amp: PluginAPI) {
  // Found once: a missing binary must not cost a check on every turn.
  let bin: string | null | undefined;
  // agent.start fires on every turn, but lessons are needed once per thread.
  const taught = new Set<string>();

  const find = (): string | null => {
    if (bin !== undefined) return bin;
    bin = null;
    if (process.env.AMERA_BIN) {
      bin = process.env.AMERA_BIN;
      return bin;
    }
    const names = process.platform === 'win32' ? ['amera.exe', 'amera'] : ['amera'];
    const dirs = [...(process.env.PATH ?? '').split(delimiter), join(homedir(), '.local', 'bin')];
    for (const dir of dirs) {
      for (const name of names) {
        const path = join(dir || '.', name);
        if (dir && existsSync(path)) {
          bin = path;
          return bin;
        }
      }
    }
    amp.logger.log('amera: binary not found (AMERA_BIN, PATH, ~/.local/bin/amera); memory disabled');
    return bin;
  };

  // The runner hands out file URIs, whose path is /c:/... on Windows and no folder at all.
  const toPath = (u: unknown): string => {
    if (typeof u === 'string') return u;
    const convert = (amp as unknown as { helpers?: { filePathFromURI?: (uri: unknown) => string } }).helpers?.filePathFromURI;
    if (convert && u) {
      try {
        return convert(u);
      } catch {
        // Not a URI: read it as text below.
      }
    }
    const s = String(u);
    return s.startsWith('file:') ? fileURLToPath(s) : s;
  };

  const workspaceRoot = (ctx: unknown): string => {
    const fromCtx = (ctx as { system?: { workspaceRoot?: unknown } } | undefined)?.system?.workspaceRoot;
    const fromAmp = (amp as unknown as { system?: { workspaceRoot?: unknown } }).system?.workspaceRoot;
    const ws = fromCtx ?? fromAmp;
    return ws ? toPath(ws) : process.cwd();
  };

  // A pooled runner host has cwd=/ and no workspace identity; skip rather than cross projects.
  const root = (ctx: unknown): string | null => {
    const dir = workspaceRoot(ctx);
    const uniform = slashes(dir);
    if (!uniform || uniform === '/' || uniform.includes('/.cache/') || uniform.includes('/.config/amp/')) return null;
    return dir;
  };

  const cwd = (ctx: unknown): string => root(ctx) ?? process.cwd();

  const own = (b: string, args: string[], opts: { cwd?: string; timeout: number; input?: string }) =>
    run(b, args, opts).then(({ stdout, stderr, code }) => {
      if (code !== 0) throw new Error(lastLine(stderr) || `amera ${args[0]} exited ${code}`);
      return stdout.trim();
    });

  amp.on('agent.start', async (event, ctx) => {
    try {
      const b = find();
      const dir = root(ctx);
      const message = typeof event.message === 'string' ? event.message.trim() : '';
      if (!b || !dir || message.length < 8) return {};
      // No --project: with cwd set, the CLI picks the same project `amera hook json` would.
      const first = !taught.has(event.thread.id);
      const out = await own(b, ['context', ...(first ? ['--lessons'] : []), '--', message.slice(0, 300)], { cwd: dir, timeout: 4000 });
      taught.add(event.thread.id);
      if (!out) return {};
      return { message: { content: out, display: false } };
    } catch (err) {
      amp.logger.log(`amera: context skipped (${String((err as Error)?.message ?? err).slice(0, 120)})`);
      return {};
    }
  });

  amp.on('agent.end', async (event, ctx) => {
    try {
      if (event.status !== 'done') return;
      const b = find();
      const dir = root(ctx);
      const messages = (event.messages ?? []) as Message[];
      const last = messages[messages.length - 1];
      if (!b || !dir || !last || last.role !== 'assistant') return;

      const reply = textOf(last);
      const calls = amp.helpers
        .toolCallsInMessages(event.messages) as unknown as Array<{ call: ToolCall; result: ToolResult }>;
      const mine = calls.filter(({ call }) => !OWN_TOOLS.has(call.tool));
      if (mine.length === 0 && reply.length < 60) return;

      const modified = new Set<string>();
      const read = new Set<string>();
      for (const { call, result } of mine) {
        const uris = amp.helpers.filesModifiedByToolCall(result as never) as unknown as Array<unknown> | undefined;
        if (uris && uris.length > 0) {
          for (const u of uris) modified.add(rel(toPath(u), dir));
        } else if (/read/i.test(call.tool)) {
          const p = call.input?.path ?? call.input?.file_path;
          if (typeof p === 'string') read.add(rel(p, dir));
        }
      }
      for (const f of modified) read.delete(f);

      // One uid per turn, so a repeated agent.end is stored once.
      const uid = last.id
        ? sha256(`${event.thread.id}\x00${last.id}`)
        : sha256(`${event.thread.id}\x00${messages.length}\x00${reply}`);

      const turn = {
        uid,
        harness: 'amp',
        session_id: event.thread.id,
        cwd: dir,
        prompt: clip(event.message, 4000),
        // Tested on the whole message, because the clipped one may have lost the line.
        ...(FROM_THREAD.test(event.message) ? { author: 'agent' } : {}),
        tool_calls: mine.slice(-80).map(({ call, result }) => ({
          tool: call.tool,
          input: clip(call.input, 400),
          status: result.status,
          output: clip(result.error ?? result.output, 600),
        })),
        files_read: [...read],
        files_modified: [...modified],
        reply: clip(reply, 6000),
        at: new Date().toISOString(),
      };
      // Wait for the process so the turn is not lost, but no longer than the hook needs.
      await own(b, ['hook', 'json'], { cwd: dir, timeout: 12000, input: JSON.stringify(turn) });
    } catch (err) {
      amp.logger.log(`amera: turn skipped (${String((err as Error)?.message ?? err).slice(0, 120)})`);
    }
  });

  amp.registerTool({
    name: 'amera_search',
    description:
      "Search the memory shared by all of the owner's machines and tools. Finds memories of this repository's company and personal ones. Never put secrets in a memory.",
    inputSchema: {
      type: 'object',
      properties: {
        query: { type: 'string', description: 'Words to search for' },
        limit: { type: 'number', description: 'At most this many results (default 5)' },
        project: { type: 'string', description: 'Only this project, e.g. "shop-api". Omit to search every project of this company.' },
        all_companies: { type: 'boolean', description: 'Search every company. Only when the user asks for it.' },
      },
      required: ['query'],
    },
    execute: async (input: { query: string; limit?: number; project?: string; all_companies?: boolean }, ctx) => {
      const b = find();
      if (!b) throw new Error('amera binary not found');
      const args = ['search', '--json', '--limit', String(input.limit ?? 5)];
      if (input.all_companies) args.push('--all');
      if (input.project?.trim()) args.push('--project', input.project.trim());
      args.push('--', input.query);
      return (await own(b, args, { cwd: cwd(ctx), timeout: 10000 })) || 'No memories matched.';
    },
  });

  amp.registerTool({
    name: 'amera_get',
    description: "Read one memory in full from the memory shared by all of the owner's machines and tools.",
    inputSchema: {
      type: 'object',
      properties: { id: { type: 'number', description: 'Memory id, as returned by amera_search' } },
      required: ['id'],
    },
    execute: async (input: { id: number | string }, ctx) => {
      const b = find();
      if (!b) throw new Error('amera binary not found');
      return await own(b, ['get', String(input.id)], { cwd: cwd(ctx), timeout: 10000 });
    },
  });

  amp.registerTool({
    name: 'amera_store',
    description:
      "Save a memory for all of the owner's machines and tools (work and personal), across Amp, Claude Code and every other tool. Never store secrets, tokens or credentials.",
    inputSchema: {
      type: 'object',
      properties: {
        content: { type: 'string', description: 'The memory to keep: a finding, decision, change or gotcha' },
        metadata: {
          type: 'object',
          description: 'Optional: project (defaults to this folder\'s project), type (bugfix|change|decision|discovery|feature|refactor|review), title, replaces (id of the one memory of the same project that this makes outdated)',
        },
      },
      required: ['content'],
    },
    execute: async (input: { content: string; metadata?: { project?: string; type?: string; title?: string; replaces?: number } }, ctx) => {
      const b = find();
      if (!b) throw new Error('amera binary not found');
      const args = ['store'];
      if (input.metadata?.project?.trim()) args.push('--project', input.metadata.project.trim());
      if (input.metadata?.type?.trim()) args.push('--type', input.metadata.type.trim());
      if (input.metadata?.title?.trim()) args.push('--title', input.metadata.title.trim());
      if (input.metadata?.replaces) args.push('--replaces', String(input.metadata.replaces));
      args.push('-');
      // The text goes on stdin, so no length limit and no shell quoting.
      return (await own(b, args, { cwd: cwd(ctx), timeout: 10000, input: input.content })) || 'Saved on this machine; amera sends it when the server can be reached.';
    },
  });
}

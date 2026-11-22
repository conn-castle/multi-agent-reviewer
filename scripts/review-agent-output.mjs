import { createHash } from 'node:crypto';
import { gunzipSync } from 'node:zlib';

const folder = '/evidence/agent-output/';
const partName = /^([0-9]{6})-([a-f0-9]{64})\.gz$/;
const taskARN = /^arn:[a-z0-9-]+:ecs:[a-z0-9-]+:[0-9]{12}:task\/[a-zA-Z0-9_-]{1,255}\/[a-f0-9]{32}$/;
const stepFolder = /^(?:providers\/(?:codex|claude|antigravity|grok|muse)\/review|extraction\/[a-z][a-z0-9_-]{0,63}|normalization)\/[a-z0-9]{16}$/;
const maxPlainBytes = 4 * 1024 * 1024;
const maxObjectBytes = maxPlainBytes + 64 * 1024;
const maxKeptBytes = 128 * 1024 * 1024;
const digest = body => createHash('sha256').update(body).digest('hex');
const count = n => Number.isSafeInteger(n) && n >= 0;
const utf8 = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true });

export function outputStep(path) {
  const offset = path.indexOf(folder);
  return offset >= 0 ? path.slice(0, offset) : undefined;
}

// A key belongs to a launch sequence when its step, ordinal and task components
// are valid; otherwise this returns undefined. Any other remainder that is not
// a part name, including one with a control character, is marked invalid. The
// Go reader's parseLaunch and parseKey apply the same rule.
function parse(path) {
  const step = outputStep(path);
  if (!stepFolder.test(step ?? '')) return undefined;
  const launch = path.slice(step.length + folder.length);
  const taskStart = launch.indexOf('/') + 1, fileStart = launch.indexOf('/', taskStart) + 1;
  if (!taskStart || !fileStart) return undefined;
  const ordinal = launch.slice(0, taskStart - 1), taskID = launch.slice(taskStart, fileStart - 1), file = launch.slice(fileStart);
  if (!/^[0-2]$/.test(ordinal)) return undefined;
  const task = Buffer.from(taskID, 'base64url');
  if (task.toString('base64url') !== taskID || !taskARN.test(task.toString())) return undefined;
  const sequence = { task: task.toString(), launch_ordinal: Number(ordinal), path: path.slice(0, path.length - file.length) };
  if (file === '') return { sequence };
  const match = partName.exec(file);
  if (!match || match[1] === '000000') return { sequence, invalid: true };
  return { sequence, file: path, number: Number(match[1]), sha256: match[2] };
}

function knownFields(obj, required, optional = []) {
  return obj && typeof obj === 'object' && !Array.isArray(obj) &&
    required.every(key => Object.hasOwn(obj, key)) &&
    Object.keys(obj).every(key => required.includes(key) || optional.includes(key));
}

function strictLine(raw) {
  const line = utf8.decode(raw);
  const object = JSON.parse(line);
  // JSON.parse discards duplicate members. Inspect member names in the same
  // parsed text, including escaped spellings, before trusting the value.
  const keys = [];
  for (const [token, name] of line.matchAll(/("(?:[^"\\]|\\.)*")\s*:|"(?:[^"\\]|\\.)*"|[{}]|-?[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?/gs)) {
    if (token === '{') {
      keys.push(new Set());
    } else if (token === '}') {
      keys.pop();
    } else if (name) {
      const key = JSON.parse(name);
      if (keys.at(-1).has(key)) throw Error('invalid_part');
      keys.at(-1).add(key);
    } else if (/^-?[0-9]/.test(token) && /[.eE]/.test(token)) {
      throw Error('invalid_part');
    }
  }
  if (!object || typeof object !== 'object') throw Error('invalid_part');
  return object;
}

function decode(part, body) {
  const { buffer: raw, engine } = gunzipSync(body, { maxOutputLength: maxPlainBytes, info: true });
  if (engine.bytesWritten !== body.length || !raw.length || raw.at(-1) !== 10) throw Error('invalid_part');
  let kept = 0;
  for (let start = 0; start < raw.length;) {
    const end = raw.indexOf(10, start);
    const line = strictLine(raw.subarray(start, end));
    if (Object.hasOwn(line, 'schema_version')) {
      if (line.schema_version !== 'agent-output.v1') throw Error('unsupported_terminal_schema');
      if (!knownFields(line, ['schema_version', 'parts', 'kept_bytes', 'dropped_bytes']) || end !== raw.length - 1 ||
          !Array.isArray(line.parts) || line.parts.length !== part.number ||
          !count(line.kept_bytes) || line.kept_bytes < kept || line.kept_bytes > maxKeptBytes || !count(line.dropped_bytes) ||
          (part.number === 1 && line.kept_bytes !== kept)) throw Error('invalid_part');
      for (const [index, item] of line.parts.entries()) {
        if (!knownFields(item, ['number', 'sha256', 'size_bytes']) || item.number !== index + 1 ||
            typeof item.sha256 !== 'string' || !/^[a-f0-9]{64}$/.test(item.sha256) || !count(item.size_bytes)) throw Error('invalid_part');
        if (item.number === part.number) {
          if (item.size_bytes !== start || item.sha256 !== digest(raw.subarray(0, start))) throw Error('invalid_part');
        } else if (item.size_bytes < 1 || item.size_bytes > maxObjectBytes) {
          throw Error('invalid_part');
        }
      }
      return { kept, terminal: line };
    }
    if (!knownFields(line, ['stream', 'data'], ['call', 'invocation', 'redacted']) ||
        typeof line.stream !== 'string' || !/^[a-z][a-z0-9.-]{0,63}$/.test(line.stream) ||
        typeof line.data !== 'string' || (Object.hasOwn(line, 'call') && !count(line.call)) ||
        (Object.hasOwn(line, 'invocation') && !count(line.invocation)) ||
        (Object.hasOwn(line, 'redacted') && typeof line.redacted !== 'boolean')) throw Error('invalid_part');
    const bytes = Buffer.from(line.data, 'base64');
    if (!bytes.length || bytes.toString('base64') !== line.data) throw Error('invalid_part');
    kept += bytes.length;
    start = end + 1;
  }
  return { kept };
}

// Sequences are ordered by launch ordinal and task ARN, and each sequence's
// gaps by part number with whole-sequence gaps first, as in the Go reader.
// Only this command then adds a sequence's `capture dropped bytes` gap, last.
export function inspectOutput(paths, read, report) {
  const sequences = new Map();
  const malformed = new Set();
  for (const path of paths) {
    const part = parse(path);
    if (!part?.sequence) {
      malformed.add(outputStep(path) + folder);
      continue;
    }
    const { sequence } = part;
    if (!sequences.has(sequence.path)) sequences.set(sequence.path, { sequence, parts: [], invalid: 0 });
    if (part.number) sequences.get(sequence.path).parts.push(part);
    else sequences.get(sequence.path).invalid++;
  }
  for (const path of malformed) report.gaps.push({ path, reason: 'invalid_part_key' });
  const ordered = [...sequences.values()].sort(({ sequence: a }, { sequence: b }) =>
    a.launch_ordinal - b.launch_ordinal || (a.task < b.task ? -1 : a.task > b.task ? 1 : 0));
  for (const { sequence, parts, invalid } of ordered) {
    const { path } = sequence;
    parts.sort((a, b) => a.number - b.number);
    const gaps = [];
    const addGap = (reason, first, last = first) => gaps.push({ path, reason, first_part: first, last_part: last });
    for (let i = 0; i < invalid; i++) addGap('invalid_part_key');
    const observed = new Map();
    const decodedKept = new Map();
    let next = 1;
    let kept = 0;
    let terminal;
    for (const [index, part] of parts.entries()) {
      if (part.number < next) continue;
      if (part.number > next) addGap('missing_part', next, part.number - 1);
      next = part.number + 1;
      if (parts[index + 1]?.number === part.number) {
        addGap('duplicate_part', part.number);
        continue;
      }
      let body;
      try { body = read(part.file, maxObjectBytes); }
      catch { addGap('read_failed', part.number); continue; }
      if (digest(body) !== part.sha256) {
        addGap('digest_mismatch', part.number);
        continue;
      }
      observed.set(part.number, { size: body.length, sha256: part.sha256 });
      try {
        const decoded = decode(part, body);
        if (kept + decoded.kept > maxKeptBytes) {
          addGap('invalid_part', part.number);
          break;
        }
        kept += decoded.kept;
        decodedKept.set(part.number, decoded.kept);
        if (decoded.terminal) {
          if (index !== parts.length - 1) addGap('unexpected_terminal', part.number);
          else terminal = decoded.terminal;
        }
      } catch (err) {
        addGap(err.message === 'unsupported_terminal_schema' ? err.message : 'invalid_part', part.number);
      }
    }
    if (!terminal) {
      addGap('missing_terminal');
    } else {
      // The declared total is at least the bytes of the listed parts that
      // verified, and each unverified listed part adds at most one part's
      // plain bytes. With no unverified part this requires equality.
      const last = terminal.parts.at(-1).number;
      let verified = decodedKept.get(last), unverified = 0;
      for (const item of terminal.parts.slice(0, -1)) {
        const actual = observed.get(item.number);
        const matches = actual && actual.size === item.size_bytes && actual.sha256 === item.sha256;
        if (actual && !matches) addGap('digest_or_size_mismatch', item.number);
        if (matches && decodedKept.has(item.number)) verified += decodedKept.get(item.number);
        else unverified++;
      }
      if (terminal.kept_bytes < verified || terminal.kept_bytes > verified + unverified * maxPlainBytes) addGap('kept_size_mismatch', last);
    }
    gaps.sort((a, b) => (a.first_part ?? 0) - (b.first_part ?? 0));
    report.captures.push({
      ...sequence, schema: terminal?.schema_version, complete: gaps.length === 0,
      integrity: gaps.length === 0 ? 'verified' : 'not_verified', parts: parts.length,
      verified_kept_bytes: kept, kept_bytes: terminal?.kept_bytes, dropped_bytes: terminal?.dropped_bytes,
    });
    for (const gap of gaps) report.gaps.push(gap);
    if (terminal?.dropped_bytes > 0) report.gaps.push({ path, reason: 'capture dropped bytes' });
  }
}

// incomplete is the caller's screened form of the reference's gap text.
export function checkOutputReference(ref, path, step, read, incomplete) {
  const part = parse(path);
  if (!part || part.invalid || outputStep(path) !== step || typeof ref.complete !== 'boolean') return 'invalid agent output reference';
  if (!part.number) {
    if (ref.complete || !ref.gap || ![0, undefined].includes(ref.size_bytes) || !['', undefined].includes(ref.sha256)) {
      return 'invalid agent output reference';
    }
    return incomplete;
  }
  if (ref.sha256 !== part.sha256 || !count(ref.size_bytes) || ref.size_bytes < 1 || ref.size_bytes > maxObjectBytes ||
      (ref.complete ? Boolean(ref.gap) : !ref.gap)) return 'invalid agent output reference';
  let body;
  try { body = read(part.file, maxObjectBytes); }
  catch { return 'referenced agent output part unreadable'; }
  if (body.length !== ref.size_bytes || digest(body) !== part.sha256) return 'Evidence size/hash mismatch';
  try {
    const { terminal } = decode(part, body);
    if (!terminal || (ref.complete && terminal.dropped_bytes)) return 'invalid agent output terminal reference';
  } catch (err) {
    return err.message === 'unsupported_terminal_schema' ? err.message : 'invalid agent output terminal reference';
  }
  return ref.complete ? undefined : incomplete;
}

export const raccoonImportLimit = 16 * 1024 * 1024;

function credentialDocument(raw, data) {
  if (Array.isArray(data)) return { count: data.length, document: raw };
  if (Object.hasOwn(data, 'accounts') || Object.hasOwn(data, 'realm') || Object.hasOwn(data, 'version')) {
    if (data.realm !== 'raccoon' || data.version !== 1 || !Array.isArray(data.accounts) || data.count !== data.accounts.length) throw new Error('document');
    return { count: data.count, document: raw };
  }
  return { count: 1, document: '[' + raw + ']' };
}

function withGroups(field, groups, options) {
  if (options.updateExisting) {
    field += ',"update_existing":true';
    groups = [];
  } else {
    if (options.appendGroups && groups.length) field += ',"append_groups":true';
    if (options.label?.trim()) field += ',"override_label":' + JSON.stringify(options.label.trim());
  }
  const body = '{' + field + ',"groups":' + JSON.stringify(groups) + '}';
  if (new TextEncoder().encode(body).length > raccoonImportLimit) throw new Error('size');
  return body;
}

function jwtDocument(raw) {
  const lines = raw.split(/\r?\n/).map(line => line.trim()).filter(Boolean);
  if (!lines.length || lines.length > 1000) throw new Error('count');
  if (lines.some(line => line.length > 32768 || !/^[a-zA-Z0-9_-]+\.[a-zA-Z0-9_-]+\.[a-zA-Z0-9_-]+$/.test(line))) {
    throw new Error('jwt');
  }
  return { count: lines.length, document: JSON.stringify(lines.map(access_token => ({ access_token }))) };
}

// Keep original JSON for the server's duplicate-key and exact UID checks.
// File names and row offsets are display data only and never leave the browser.
export async function readRaccoonFiles(files, replace = false) {
  const list = Array.from(files);
  if (!list.length || list.length > (replace ? 1 : 1000)) throw new Error('count');
  const bytes = list.reduce((sum, file) => sum + file.size, 0);
  if (bytes > raccoonImportLimit) throw new Error('size');
  const documents = [], origins = [];
  const append = ({ count, document }, index) => {
    if (!count || origins.length + count > (replace ? 1 : 1000)) throw new Error('count');
    documents.push(document);
    for (let row = 1; row <= count; row++) origins.push({ file: index + 1, row });
  };
  for (const [index, file] of list.entries()) {
    const raw = (await file.text()).trim();
    if (/\.txt$/i.test(file.name) && !/^[\[{]/.test(raw)) {
      if (file.size > raccoonImportLimit) throw new Error('size');
      append(jwtDocument(raw), index);
      continue;
    }
    if (/\.jsonl$/i.test(file.name) || /\.txt$/i.test(file.name) && raw.startsWith('{') && /}\s*\r?\n\s*{/.test(raw)) {
      const lines = raw.split(/\r?\n/).map(line => line.trim()).filter(Boolean);
      if (!lines.length || lines.length > 1000) throw new Error('count');
      for (const line of lines) {
        let item;
        try { item = JSON.parse(line); } catch { throw new Error('json:' + (index + 1)); }
        if (!item || Array.isArray(item) || typeof item !== 'object' || !Object.hasOwn(item, 'access_token')) throw new Error('document');
      }
      append({ document: '[' + lines.join(',') + ']', count: lines.length }, index);
      continue;
    }
    let data;
    try { data = JSON.parse(raw); }
    catch { throw new Error('json:' + (index + 1)); }
    if (!data || typeof data !== 'object') throw new Error('json:' + (index + 1));
    if (data.format === 'workbuddy2api-raccoon' || data.format === 'workbuddy2api-accounts') {
      if (replace || list.length !== 1) throw new Error('separate');
      if (data.format === 'workbuddy2api-raccoon' && data.version === 1 &&
          [data.salt, data.nonce, data.ciphertext].every(v => typeof v === 'string' && v.length)) {
        return { kind: 'encrypted', raw, name: file.name };
      }
      if (data.format === 'workbuddy2api-accounts' && data.version === 2 && data.mode === 'metadata' &&
          Array.isArray(data.accounts) && data.accounts.length && data.accounts.every(a => a?.provider === 'raccoon')) {
        if (file.size > raccoonImportLimit) throw new Error('size');
        return { kind: 'metadata', raw, name: file.name };
      }
      throw new Error('document');
    }
    if (Object.hasOwn(data, 'format')) throw new Error('document');
    append(credentialDocument(raw, data), index);
  }
  const source = { kind: 'credentials', documents, origins,
    name: list.length === 1 ? list[0].name : list.length + ' 个文件' };
  raccoonFileBody(source, []);
  return source;
}

export function raccoonFileBody(source, groups, password = '', options = {}) {
  if (source.kind === 'encrypted') {
    return '{"bundle":' + source.raw + ',"groups":' + JSON.stringify(groups) + ',"password":' + JSON.stringify(password) + '}';
  }
  if (source.kind === 'metadata') return '{"document":' + source.raw + '}';
  const { documents } = source;
  const field = documents.length > 1 ? '"documents":[' + documents.join(',') + ']'
    : (documents[0].startsWith('[') ? '"accounts":' : '"document":') + documents[0];
  return withGroups(field, groups, options);
}

export function raccoonImportStep(kind, preview) {
  if (kind === 'metadata') return '/admin/accounts/import/' + (preview ? 'preview/v2' : 'v2');
  return '/admin/providers/raccoon/accounts/' + (kind === 'encrypted'
    ? (preview ? 'transfer/preview' : 'transfer/import')
    : (preview ? 'import/preview' : 'import'));
}

export function raccoonReceipt(reply, kind, preview) {
  if (!Array.isArray(reply?.results) || !reply.results.length) throw new Error('invalid_receipt');
  if (kind === 'metadata') {
    if (reply.version !== 2 || reply.mode !== 'metadata') throw new Error('invalid_receipt');
    const results = reply.results.map((row, index) => ({ ...row, index, account_id: row.source_account_id }));
    return { preview, results, success: results.filter(row => row.status === (preview ? 'ready' : 'success')).length };
  }
  if (reply.preview !== preview) throw new Error('invalid_receipt');
  if (preview && !/^[a-f0-9]{64}$/.test(reply.preview_id || '')) throw new Error('raccoon_preview_changed');
  return reply;
}

export function raccoonImportRequest(body, preview, selected) {
  const headers = { 'Content-Type': 'application/json' };
  if (preview) {
    if (!/^[a-f0-9]{64}$/.test(preview.preview_id || '')) throw new Error('raccoon_preview_changed');
    headers['X-Raccoon-Preview'] = preview.preview_id;
    if (selected) {
      const valid = new Set(preview.results.filter(r => r.status === 'new').map(r => r.index));
      if (!selected.length || selected.some(i => !valid.has(i)) || new Set(selected).size !== selected.length) throw new Error('invalid_selection');
      if (selected.length !== valid.size) {
        headers['X-Raccoon-Preview'] = 'selected.' + preview.preview_id;
        headers['X-Raccoon-Selection'] = JSON.stringify(selected);
      }
    }
  }
  return { method: 'POST', headers, body };
}

export { accountPolicyDraft as raccoonPolicyDraft } from './providerAccounts.js';

// Progress alone does not prove the whole batch committed. Require the receipt.
export async function readImportProgress(response, onProgress) {
  const reader = response.body.getReader();
  const decoder = new TextDecoder('utf-8', { fatal: true });
  let buffer = '', count = 0, total = 0, succeeded = 0, receipt;
  const line = text => {
    if (!text.trim()) return;
    const row = JSON.parse(text);
    if (receipt) throw new Error('invalid_import_progress');
    if (row?.preview === false && Array.isArray(row.results)) {
      if (row.success !== succeeded) throw new Error('invalid_import_progress');
      receipt = row;
      return;
    }
    if (!Number.isInteger(row?.total) || row.total < 1 || row.total > 1000 ||
      (total && row.total !== total) || row.completed !== count + 1 || row.completed > row.total ||
      ![succeeded, succeeded + 1].includes(row.success)) throw new Error('invalid_import_progress');
    total = row.total;
    count = row.completed;
    succeeded = row.success;
    onProgress({ total, completed: count, success: succeeded });
  };
  try {
    for (;;) {
      const { done, value } = await reader.read();
      buffer += decoder.decode(value, { stream: !done });
      const lines = buffer.split('\n');
      buffer = lines.pop();
      for (const part of lines) line(part);
      if (done) break;
    }
    line(buffer);
    if (!receipt) throw new Error('incomplete_import');
    return receipt;
  } catch (err) {
    await reader.cancel().catch(() => {});
    throw err;
  } finally { reader.releaseLock(); }
}

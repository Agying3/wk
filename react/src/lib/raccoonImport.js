export const raccoonImportLimit = 4 * 1024 * 1024;

function credentialDocument(raw, data) {
  if (Array.isArray(data)) return { count: data.length, document: raw };
  if (Object.hasOwn(data, 'accounts') || Object.hasOwn(data, 'realm') || Object.hasOwn(data, 'version')) {
    if (data.realm !== 'raccoon' || data.version !== 1 || !Array.isArray(data.accounts) || data.count !== data.accounts.length) throw new Error('document');
    return { count: data.count, document: raw };
  }
  return { count: 1, document: '[' + raw + ']' };
}

function withGroups(field, groups) {
  const body = '{' + field + ',"groups":' + JSON.stringify(groups) + '}';
  if (new TextEncoder().encode(body).length > raccoonImportLimit) throw new Error('size');
  return body;
}

export function raccoonImportBody(input, groups = [], replace = false) {
  const raw = input.trim();
  if (!raw || new TextEncoder().encode(raw).length > raccoonImportLimit) throw new Error('size');
  let count, document;
  if (/^[\[{]/.test(raw)) {
    ({ count, document } = credentialDocument(raw, JSON.parse(raw)));
  } else {
    const lines = raw.split(/\r?\n/).map(line => line.trim()).filter(Boolean);
    count = lines.length;
    document = JSON.stringify(lines.map(access_token => ({ access_token })));
  }
  if (!count || count > (replace ? 1 : 100)) throw new Error('count');
  return raccoonFileBody({ kind: 'credentials', documents: [document] }, replace ? [] : groups);
}

// Keep original JSON for the server's duplicate-key and exact UID checks.
// File names and row offsets are display data only and never leave the browser.
export async function readRaccoonFiles(files, replace = false) {
  const list = Array.from(files);
  if (!list.length || list.length > (replace ? 1 : 100)) throw new Error('count');
  const bytes = list.reduce((sum, file) => sum + file.size, 0);
  if (bytes > (list.length === 1 && !replace ? 16 : 4) * 1024 * 1024) throw new Error('size');
  const documents = [], origins = [];
  for (const [index, file] of list.entries()) {
    const raw = (await file.text()).trim();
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
    const { count, document } = credentialDocument(raw, data);
    if (!count || origins.length + count > (replace ? 1 : 100)) throw new Error('count');
    documents.push(document);
    for (let row = 1; row <= count; row++) origins.push({ file: index + 1, row });
  }
  const source = { kind: 'credentials', documents, origins,
    name: list.length === 1 ? list[0].name : list.length + ' 个文件' };
  raccoonFileBody(source, []);
  return source;
}

export function raccoonFileBody(source, groups, password = '') {
  if (source.kind === 'encrypted') {
    return '{"bundle":' + source.raw + ',"groups":' + JSON.stringify(groups) + ',"password":' + JSON.stringify(password) + '}';
  }
  if (source.kind === 'metadata') return '{"document":' + source.raw + '}';
  const { documents } = source;
  const field = documents.length > 1 ? '"documents":[' + documents.join(',') + ']'
    : (documents[0].startsWith('[') ? '"accounts":' : '"document":') + documents[0];
  return withGroups(field, groups);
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

export function raccoonImportRequest(body, preview) {
  const headers = { 'Content-Type': 'application/json' };
  if (preview) {
    if (!/^[a-f0-9]{64}$/.test(preview.preview_id || '')) throw new Error('raccoon_preview_changed');
    headers['X-Raccoon-Preview'] = preview.preview_id;
  }
  return { method: 'POST', headers, body };
}

export function raccoonPolicyDraft(account) {
  return {
    policy_revision: account.policy_revision,
    weight: account.weight ?? 1,
    reserve_credits: account.reserve_credits ?? null,
    disabled_models: [...(account.disabled_models || [])],
  };
}

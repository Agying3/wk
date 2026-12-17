import React, { useEffect, useRef, useState } from 'react';
import { Form } from 'antd';
import { createFieldDraft } from '../lib/settingsState.js';

// Background snapshots update pristine fields only. A server echo cannot erase
// changes typed during save; a duplicate submit never sends a second write.
export default function DraftForm({ form: supplied, initialValues, onValuesChange, onFinish, children, ...props }) {
  const [owned] = Form.useForm();
  const form = supplied || owned;
  const draft = useRef(null), submitting = useRef(false), alive = useRef(true);
  const [busy, setBusy] = useState(false);
  if (!draft.current) draft.current = createFieldDraft();
  const snapshotKey = JSON.stringify(initialValues || {});
  useEffect(() => { form.setFieldsValue(draft.current.sync(initialValues)); }, [snapshotKey, form]);
  useEffect(() => { alive.current = true; return () => { alive.current = false; }; }, []);
  const submit = async values => {
    if (submitting.current) return;
    submitting.current = true; setBusy(true);
    try {
      const submitted = structuredClone(values);
      const result = await onFinish?.(submitted);
      if (result !== null && alive.current) draft.current.saved(submitted, form.getFieldsValue());
    } finally { submitting.current = false; if (alive.current) setBusy(false); }
  };
  return <Form {...props} form={form} initialValues={initialValues} onFinish={submit}
    onValuesChange={(changed, all) => { draft.current.changed(changed); onValuesChange?.(changed, all); }}>
    <fieldset disabled={busy} style={{ border: 0, margin: 0, padding: 0, display: 'contents' }}>{children}</fieldset>
  </Form>;
}

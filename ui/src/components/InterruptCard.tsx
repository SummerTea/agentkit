import { useEffect, useState } from "react";

import type {
  FormField,
  InterruptRequest,
  InterruptedResult,
  ResumeDecisionPayload,
} from "../api";
import {
  AlertCircleIcon,
  CheckIcon,
  ChevronRightIcon,
  LoaderIcon,
  ShieldIcon,
  XIcon,
} from "./Icons";

interface InterruptCardProps {
  interrupt: InterruptedResult;
  submitting: boolean;
  onSubmit: (decisions: Record<string, ResumeDecisionPayload>) => void;
}

function initFormDefaults(req: InterruptRequest): Record<string, unknown> {
  const values: Record<string, unknown> = {};
  for (const f of req.form?.fields ?? []) {
    if (f.type === "boolean") {
      values[f.name] = typeof f.default === "boolean" ? f.default : false;
    } else if (f.type === "multiselect") {
      if (Array.isArray(f.default)) {
        values[f.name] = f.default.map((x) => String(x));
      } else {
        values[f.name] = [];
      }
    } else if (f.type === "select") {
      if (typeof f.default === "string" && f.default !== "") {
        values[f.name] = f.default;
      } else {
        values[f.name] = f.options?.[0] ?? "";
      }
    } else if (f.default !== undefined && f.default !== null) {
      values[f.name] = String(f.default);
    } else {
      values[f.name] = "";
    }
  }
  return values;
}

function formatArgsPretty(raw?: string): string {
  if (!raw || raw.trim() === "" || raw.trim() === "{}") return "";
  try {
    return JSON.stringify(JSON.parse(raw), null, 2);
  } catch {
    return raw;
  }
}

function isFieldMissing(f: FormField, val: unknown): boolean {
  if (!f.required) return false;
  if (f.type === "boolean") return false;
  if (f.type === "multiselect") {
    return !Array.isArray(val) || val.length === 0;
  }
  if (f.type === "number") {
    return val === "" || val === undefined || val === null || Number.isNaN(Number(val));
  }
  return String(val ?? "").trim() === "";
}

function coerceFieldValue(f: FormField, val: unknown): unknown {
  if (f.type === "number") {
    if (val === "" || val === undefined || val === null) return undefined;
    const n = Number(val);
    return Number.isFinite(n) ? n : val;
  }
  if (f.type === "boolean") {
    return Boolean(val);
  }
  if (f.type === "multiselect") {
    return Array.isArray(val) ? val.map((v) => String(v)) : [];
  }
  return typeof val === "string" ? val : String(val ?? "");
}

export function InterruptCard({ interrupt, submitting, onSubmit }: InterruptCardProps) {
  const [formValues, setFormValues] = useState<Record<string, Record<string, unknown>>>({});
  const [comments, setComments] = useState<Record<string, string>>({});
  const [batchChoices, setBatchChoices] = useState<Record<string, boolean>>({});
  const [expandedArgs, setExpandedArgs] = useState<Record<string, boolean>>({});
  const [validationError, setValidationError] = useState<string | null>(null);

  useEffect(() => {
    const nextForms: Record<string, Record<string, unknown>> = {};
    const nextChoices: Record<string, boolean> = {};
    for (const req of interrupt.requests) {
      if (req.kind === "form" && req.form) {
        nextForms[req.interruptId] = initFormDefaults(req);
      }
      nextChoices[req.interruptId] = true;
    }
    setFormValues(nextForms);
    setComments({});
    setBatchChoices(nextChoices);
    setExpandedArgs({});
    setValidationError(null);
  }, [interrupt]);

  const single = interrupt.requests.length === 1 ? interrupt.requests[0] : null;
  const hasOnlyForms = interrupt.requests.every((r) => r.kind === "form");

  const updateField = (interruptId: string, fieldName: string, nextVal: unknown) => {
    setValidationError(null);
    setFormValues((prev) => ({
      ...prev,
      [interruptId]: {
        ...(prev[interruptId] ?? {}),
        [fieldName]: nextVal,
      },
    }));
  };

  const toggleMultiselectOption = (interruptId: string, fieldName: string, opt: string) => {
    const cur = formValues[interruptId]?.[fieldName];
    const list = Array.isArray(cur) ? cur.map((x) => String(x)) : [];
    const exists = list.includes(opt);
    const next = exists ? list.filter((x) => x !== opt) : [...list, opt];
    updateField(interruptId, fieldName, next);
  };

  const buildApprovedDecisions = (forceApprove?: boolean): Record<string, ResumeDecisionPayload> | null => {
    const out: Record<string, ResumeDecisionPayload> = {};
    for (const req of interrupt.requests) {
      const approved = forceApprove !== undefined ? forceApprove : (batchChoices[req.interruptId] ?? true);
      const comment = (comments[req.interruptId] ?? "").trim();

      if (req.kind === "form" && req.form && approved) {
        const rawMap = formValues[req.interruptId] ?? {};
        const coerced: Record<string, unknown> = {};
        for (const f of req.form.fields) {
          const val = rawMap[f.name];
          if (isFieldMissing(f, val)) {
            setValidationError(`请填写必填字段「${f.label || f.name}」`);
            return null;
          }
          const finalVal = coerceFieldValue(f, val);
          if (finalVal !== undefined) {
            coerced[f.name] = finalVal;
          }
        }
        out[req.interruptId] = {
          approved: true,
          comment: comment || undefined,
          formData: coerced,
        };
      } else {
        out[req.interruptId] = {
          approved,
          comment: comment || undefined,
        };
      }
    }
    return out;
  };

  const handleSingleAction = (approved: boolean) => {
    if (submitting) return;
    const decisions = buildApprovedDecisions(approved);
    if (!decisions) return;
    onSubmit(decisions);
  };

  const handleBatchSubmit = () => {
    if (submitting) return;
    const decisions = buildApprovedDecisions();
    if (!decisions) return;
    onSubmit(decisions);
  };

  return (
    <section className="ak-interrupt-card" aria-label="人工审批与反馈">
      <header className="ak-interrupt-head">
        <div className="ak-interrupt-title-row">
          <span className="ak-interrupt-badge-icon">
            <ShieldIcon size={14} />
          </span>
          <span className="ak-interrupt-heading">
            {hasOnlyForms ? "等待补充人工信息" : "等待人工操作审批"}
          </span>
          {interrupt.requests.length > 1 && (
            <span className="ak-pill">{interrupt.requests.length} 项待确认</span>
          )}
        </div>
        <span className="ak-interrupt-cp">{interrupt.checkpointId.slice(0, 18)}</span>
      </header>

      <div className="ak-interrupt-body">
        {interrupt.requests.map((req) => {
          const argsPretty = formatArgsPretty(req.arguments);
          const argsOpen = Boolean(expandedArgs[req.interruptId]);
          const risk = (req.riskLevel || "medium").toLowerCase();

          if (req.kind === "form" && req.form) {
            const values = formValues[req.interruptId] ?? {};
            return (
              <div key={req.interruptId} className="ak-interrupt-item">
                <div className="ak-form-head">
                  <div className="ak-form-title">{req.form.title}</div>
                  {req.form.description && (
                    <div className="ak-form-desc">{req.form.description}</div>
                  )}
                </div>

                <div className="ak-form-fields">
                  {req.form.fields.map((f) => {
                    const val = values[f.name];
                    return (
                      <div key={f.name} className="ak-form-field">
                        <label className="ak-form-label" htmlFor={`${req.interruptId}-${f.name}`}>
                          <span>{f.label || f.name}</span>
                          {f.required && <span className="ak-form-req">*</span>}
                        </label>
                        {f.description && (
                          <div className="ak-form-help">{f.description}</div>
                        )}

                        {f.type === "textarea" ? (
                          <textarea
                            id={`${req.interruptId}-${f.name}`}
                            className="ak-form-textarea"
                            rows={3}
                            placeholder={f.placeholder || ""}
                            disabled={submitting}
                            value={String(val ?? "")}
                            onChange={(e) => updateField(req.interruptId, f.name, e.target.value)}
                          />
                        ) : f.type === "number" ? (
                          <input
                            id={`${req.interruptId}-${f.name}`}
                            type="number"
                            className="ak-form-input"
                            placeholder={f.placeholder || ""}
                            disabled={submitting}
                            value={String(val ?? "")}
                            onChange={(e) => updateField(req.interruptId, f.name, e.target.value)}
                          />
                        ) : f.type === "boolean" ? (
                          <label className="ak-form-switch">
                            <input
                              id={`${req.interruptId}-${f.name}`}
                              type="checkbox"
                              disabled={submitting}
                              checked={Boolean(val)}
                              onChange={(e) => updateField(req.interruptId, f.name, e.target.checked)}
                            />
                            <span>{Boolean(val) ? "是 / 开启" : "否 / 关闭"}</span>
                          </label>
                        ) : f.type === "select" ? (
                          <select
                            id={`${req.interruptId}-${f.name}`}
                            className="ak-form-select"
                            disabled={submitting}
                            value={String(val ?? "")}
                            onChange={(e) => updateField(req.interruptId, f.name, e.target.value)}
                          >
                            {(f.options ?? []).map((opt) => (
                              <option key={opt} value={opt}>
                                {opt}
                              </option>
                            ))}
                          </select>
                        ) : f.type === "multiselect" ? (
                          <div className="ak-form-check-grid">
                            {(f.options ?? []).map((opt) => {
                              const selected = Array.isArray(val) && val.map(String).includes(opt);
                              return (
                                <button
                                  key={opt}
                                  type="button"
                                  disabled={submitting}
                                  className={`ak-form-multi-chip ${selected ? "is-selected" : ""}`}
                                  onClick={() => toggleMultiselectOption(req.interruptId, f.name, opt)}
                                >
                                  {selected && <CheckIcon size={11} />}
                                  <span>{opt}</span>
                                </button>
                              );
                            })}
                          </div>
                        ) : (
                          <input
                            id={`${req.interruptId}-${f.name}`}
                            type="text"
                            className="ak-form-input"
                            placeholder={f.placeholder || ""}
                            disabled={submitting}
                            value={String(val ?? "")}
                            onChange={(e) => updateField(req.interruptId, f.name, e.target.value)}
                          />
                        )}
                      </div>
                    );
                  })}
                </div>
              </div>
            );
          }

          return (
            <div key={req.interruptId} className="ak-interrupt-item">
              <div className="ak-approval-head">
                <div className="ak-approval-tool">
                  <code>{req.toolName}</code>
                  <span className={`ak-risk-pill is-${risk}`}>
                    {risk === "high" ? "高风险" : risk === "low" ? "低风险" : "中风险"}
                  </span>
                </div>
                {!single && (
                  <div className="ak-batch-toggle">
                    <button
                      type="button"
                      disabled={submitting}
                      className={`ak-mini-btn ${batchChoices[req.interruptId] ? "is-active" : ""}`}
                      onClick={() => setBatchChoices((p) => ({ ...p, [req.interruptId]: true }))}
                    >
                      批准
                    </button>
                    <button
                      type="button"
                      disabled={submitting}
                      className={`ak-mini-btn ${!batchChoices[req.interruptId] ? "is-reject" : ""}`}
                      onClick={() => setBatchChoices((p) => ({ ...p, [req.interruptId]: false }))}
                    >
                      拒绝
                    </button>
                  </div>
                )}
              </div>

              {req.reason && <div className="ak-approval-reason">{req.reason}</div>}
              {req.toolDesc && <div className="ak-approval-desc">{req.toolDesc}</div>}

              {argsPretty && (
                <div className="ak-approval-args">
                  <button
                    type="button"
                    className="ak-approval-args-toggle"
                    onClick={() =>
                      setExpandedArgs((p) => ({ ...p, [req.interruptId]: !p[req.interruptId] }))
                    }
                  >
                    <ChevronRightIcon size={12} className={argsOpen ? "ak-rot-90" : ""} />
                    <span>查看调用参数</span>
                  </button>
                  {argsOpen && <pre className="ak-tool-pre">{argsPretty}</pre>}
                </div>
              )}

              <input
                type="text"
                className="ak-form-input ak-approval-comment"
                placeholder="审批备注（可选，将反馈给模型）"
                disabled={submitting}
                value={comments[req.interruptId] ?? ""}
                onChange={(e) =>
                  setComments((p) => ({ ...p, [req.interruptId]: e.target.value }))
                }
              />
            </div>
          );
        })}
      </div>

      {validationError && (
        <div className="ak-interrupt-err" role="alert">
          <AlertCircleIcon size={13} />
          <span>{validationError}</span>
        </div>
      )}

      <footer className="ak-interrupt-foot">
        {single ? (
          <>
            <button
              type="button"
              className="ak-btn ak-btn-secondary"
              disabled={submitting}
              onClick={() => handleSingleAction(false)}
            >
              <XIcon size={13} />
              <span>
                {single.kind === "form"
                  ? single.form?.cancelLabel || "取消"
                  : "拒绝执行"}
              </span>
            </button>
            <button
              type="button"
              className="ak-btn ak-btn-primary"
              disabled={submitting}
              onClick={() => handleSingleAction(true)}
            >
              {submitting ? <LoaderIcon size={13} className="ak-spin" /> : <CheckIcon size={13} />}
              <span>
                {single.kind === "form"
                  ? single.form?.submitLabel || "提交并继续"
                  : "批准执行"}
              </span>
            </button>
          </>
        ) : (
          <>
            <button
              type="button"
              className="ak-btn ak-btn-secondary"
              disabled={submitting}
              onClick={() => handleSingleAction(false)}
            >
              <XIcon size={13} />
              <span>全部拒绝</span>
            </button>
            <button
              type="button"
              className="ak-btn ak-btn-primary"
              disabled={submitting}
              onClick={handleBatchSubmit}
            >
              {submitting ? <LoaderIcon size={13} className="ak-spin" /> : <CheckIcon size={13} />}
              <span>提交全部决策</span>
            </button>
          </>
        )}
      </footer>
    </section>
  );
}

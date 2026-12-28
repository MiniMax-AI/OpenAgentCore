import { Markdown } from './Markdown';
import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { t, tn } from '../../core/i18n';
import { SSEError, subscribeSessionStream } from '../../core/sse';
import { APIRequestError, type BudgetLimit, type OutcomeEvaluation, type Session, type SessionEvent, type SessionThread } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { IdChip, PageHead, RowActions, Tabs } from '../ui/controls';
import { Icon } from '../ui/icons';
import { DistributedTraceView } from '../traces/DistributedTraceView';

const STATUS_LABEL: Record<string, string> = { running: t('running'), idle: t('idle'), rescheduling: t('rescheduling'), terminated: t('terminated') };
const ACCESS_LABEL: Record<string, string> = { read_write: t('read_write'), read_only: t('read_only') };
const OUTCOME_RESULT_LABEL: Record<string, string> = {
  pending: t('pending'),
  running: t('running'),
  satisfied: t('satisfied'),
  needs_revision: t('needs_revision'),
  max_iterations_reached: t('max_iterations_reached'),
  failed: t('failed'),
  interrupted: t('interrupted'),
};
const STOP_REASON_LABEL: Record<string, string> = {
  requires_action: t('requires action'),
  retries_exhausted: t('retries exhausted'),
  budget_reached: t('budget reached'),
  refusal: t('refusal'),
  interrupted: t('interrupted'),
  terminated: t('terminated'),
};

interface PreviewState {
  id: string;
  type: 'agent.message' | 'agent.thinking';
  text: string;
}

function renderTextBlocks(content: SessionEvent['content'] | string): string {
  if (typeof content === 'string') return content;
  if (!Array.isArray(content)) return '';
  return content
    .map((blk) => {
      if (blk.type === 'text' && typeof blk.text === 'string') return blk.text;
      return JSON.stringify(blk);
    })
    .join('\n');
}

// An image in a message as something an <img> shows, or '' for any other block.
function imageSource(blk: { type: string; [k: string]: unknown }): string {
  const src = blk.source as { type?: string; media_type?: string; data?: string } | undefined;
  return blk.type === 'image' && src?.type === 'base64' && src.media_type && src.data ? `data:${src.media_type};base64,${src.data}` : '';
}

// What a tool call shows: a shell command as the command, a file tool as its path and
// the text it carries, anything else as JSON.
// The call a result answers. An MCP tool's result names it in mcp_tool_use_id.
function answeredCall(ev: SessionEvent): string | undefined {
  return ev.type === 'agent.mcp_tool_result' ? ev.mcp_tool_use_id : ev.tool_use_id;
}

function toolCallView(input: unknown): { target?: string; body?: string } {
  if (input && typeof input === 'object') {
    const fields = input as Record<string, unknown>;
    const names = Object.keys(fields);
    // Models often add a description or a timeout beside the command; neither is worth the JSON.
    if (typeof fields.command === 'string' && names.every((k) => ['command', 'description', 'timeout'].includes(k))) {
      return { body: `$ ${fields.command}` };
    }
    const pathKey = ['path', 'file_path'].find((k) => typeof fields[k] === 'string');
    if (pathKey && names.every((k) => k === pathKey || k === 'content')) {
      return { target: fields[pathKey] as string, body: typeof fields.content === 'string' ? fields.content : undefined };
    }
  }
  return { body: JSON.stringify(input ?? {}, null, 2) };
}

export const SessionDetailPage: React.FC<{
  sessionId: string;
  navigate: (subpath: string) => void;
}> = ({ sessionId, navigate }) => {
  const { api, canEdit, config, currentGroupId, workspaceEpoch, onUnauthorized } = useAuth();
  const [session, setSession] = useState<Session | null>(null);
  const [events, setEvents] = useState<SessionEvent[]>([]);
  const [previews, setPreviews] = useState<Record<string, PreviewState>>({});
  const [sseConnected, setSseConnected] = useState(false);
  // Updates normally arrive live and need no indicator. Say so only when the stream has
  // been down long enough that the page may be behind.
  const [streamLost, setStreamLost] = useState(false);
  useEffect(() => {
    if (sseConnected) {
      setStreamLost(false);
      return;
    }
    const timer = window.setTimeout(() => setStreamLost(true), 4000);
    return () => window.clearTimeout(timer);
  }, [sseConnected]);
  const [prompt, setPrompt] = useState('');
  const [customReplies, setCustomReplies] = useState<Record<string, string>>({});
  const [sending, setSending] = useState(false);
  const [error, setError] = useState('');
  const [activeTab, setActiveTab] = useState<'timeline' | 'threads' | 'outcomes' | 'budget' | 'trace'>('timeline');
  // What is beside the conversation: threads, outcomes, the budget, the trace, what it runs with.
  const [advanced, setAdvanced] = useState(false);
  const [threads, setThreads] = useState<SessionThread[]>([]);
  const [selectedThreadId, setSelectedThreadId] = useState<string | null>(null);
  const [threadEvents, setThreadEvents] = useState<SessionEvent[]>([]);
  const [outcomes, setOutcomes] = useState<OutcomeEvaluation[]>([]);
  const [outDesc, setOutDesc] = useState('');
  const [outRubric, setOutRubric] = useState('');
  const [outMaxIter, setOutMaxIter] = useState('3');
  const [budgetTokInput, setBudgetTokInput] = useState('');
  const [budgetSecInput, setBudgetSecInput] = useState('');
  const [budgetUsdInput, setBudgetUsdInput] = useState('');

  const [actionBusy, setActionBusy] = useState(false);
  const [inspectingThread, setInspectingThread] = useState(false);
  const timelineRef = useRef<HTMLDivElement | null>(null);
  const lastEventIdRef = useRef<string | undefined>(undefined);
  const metaReqRef = useRef(0);
  const threadReqRef = useRef(0);
  const activeKeyRef = useRef(`${workspaceEpoch}:${sessionId}`);
  activeKeyRef.current = `${workspaceEpoch}:${sessionId}`;

  const loadAllSnapshotEvents = useCallback(async (): Promise<SessionEvent[]> => {
    const out: SessionEvent[] = [];
    const seen = new Set<string>();
    let pageCursor: string | undefined = undefined;
    for (let i = 0; i < 20; i += 1) {
      const res = await api.listSessionEvents(sessionId, 500, pageCursor);
      for (const ev of res.data || []) {
        if (!ev.id || !seen.has(ev.id)) {
          if (ev.id) seen.add(ev.id);
          out.push(ev);
        }
      }
      if (!res.next_page) break;
      pageCursor = res.next_page;
    }
    return out;
  }, [api, sessionId]);

  useEffect(() => {
    let disposed = false;
    let unsub: (() => void) | null = null;
    let retryTimer: number | null = null;

    metaReqRef.current += 1;
    threadReqRef.current += 1;
    setSession(null);
    setEvents([]);
    setPreviews({});
    setThreads([]);
    setSelectedThreadId(null);
    setThreadEvents([]);
    setOutcomes([]);
    setActiveTab('timeline');
    setOutDesc('');
    setOutRubric('');
    setOutMaxIter('3');
    setBudgetTokInput('');
    setBudgetSecInput('');
    setBudgetUsdInput('');
    setError('');
    setActionBusy(false);
    setInspectingThread(false);
    setSending(false);
    setSseConnected(false);
    lastEventIdRef.current = undefined;

    const connect = () => {
      if (disposed) return;
      unsub = subscribeSessionStream(sessionId, {
        apiBase: config.api_base || '/v1',
        groupId: currentGroupId,
        lastEventId: lastEventIdRef.current,
        onOpen: () => {
          if (!disposed) setSseConnected(true);
        },
        onError: (err) => {
          if (disposed) return;
          setSseConnected(false);
          if (err instanceof SSEError && err.status === 401) {
            onUnauthorized();
            return;
          }
          if (err instanceof SSEError && (err.status === 400 || err.status === 403 || err.status === 404)) {
            setError(err.message);
            return;
          }
          retryTimer = window.setTimeout(connect, 1000);
        },
        onMessage: (msg) => {
          if (disposed) return;
          const evType = msg.event;
          const data = msg.data;

          if (evType === 'event_start') {
            const evObj = (data.event || {}) as { id?: string; type?: string };
            if (evObj.id && (evObj.type === 'agent.message' || evObj.type === 'agent.thinking')) {
              const pType = evObj.type;
              const pId = evObj.id;
              setPreviews((prev) => ({
                ...prev,
                [pId]: prev[pId] || { id: pId, type: pType, text: '' },
              }));
            }
            return;
          }

          if (evType === 'event_delta') {
            const targetId = typeof data.event_id === 'string' ? data.event_id : '';
            const delta = (data.delta || {}) as Record<string, unknown>;
            if (!targetId) return;
            let chunk = '';
            const inferredType: PreviewState['type'] =
              delta.type === 'thinking_delta' ? 'agent.thinking' : 'agent.message';
            if (delta.type === 'content_delta') {
              const content = (delta.content || {}) as Record<string, unknown>;
              if (typeof content.text === 'string') chunk = content.text;
            } else if (delta.type === 'thinking_delta' && typeof delta.thinking === 'string') {
              chunk = delta.thinking;
            }
            if (chunk) {
              setPreviews((prev) => {
                const cur = prev[targetId] || { id: targetId, type: inferredType, text: '' };
                return {
                  ...prev,
                  [targetId]: { ...cur, text: cur.text + chunk },
                };
              });
            }
            return;
          }

          const settled = data as unknown as SessionEvent;
          if (!settled.type) return;
          if (msg.id) {
            lastEventIdRef.current = msg.id;
          } else if (settled.id) {
            lastEventIdRef.current = settled.id;
          }

          setEvents((prev) => {
            if (settled.id && prev.some((e) => e.id === settled.id)) {
              return prev;
            }
            return [...prev, settled];
          });

          if (settled.id) {
            setPreviews((prev) => {
              if (!prev[settled.id]) return prev;
              const copy = { ...prev };
              delete copy[settled.id];
              return copy;
            });
          }

          if (settled.type === 'session.status_running') {
            setSession((prev) => (prev ? { ...prev, status: 'running' } : prev));
          } else if (settled.type === 'session.status_idle') {
            setPreviews({});
            setSession((prev) => (prev ? { ...prev, status: 'idle' } : prev));
          } else if (settled.type === 'session.status_terminated') {
            setPreviews({});
            setSession((prev) => (prev ? { ...prev, status: 'terminated' } : prev));
          }
        },
      });
    };

    (async () => {
      try {
        const [sessRes, list] = await Promise.all([
          api.getSession(sessionId),
          loadAllSnapshotEvents(),
        ]);
        if (disposed) return;
        setSession(sessRes);
        setEvents(list);
        const lastSettled = [...list].reverse().find((e) => e.id && e.processed_at != null);
        if (lastSettled?.id) {
          lastEventIdRef.current = lastSettled.id;
        }
        connect();
      } catch (err) {
        if (!disposed) {
          setError(err instanceof APIRequestError ? err.message : t('Failed to load session'));
        }
      }
    })();

    return () => {
      disposed = true;
      if (retryTimer !== null) window.clearTimeout(retryTimer);
      unsub?.();
      setSseConnected(false);
    };
  }, [api, sessionId, config.api_base, currentGroupId, workspaceEpoch, loadAllSnapshotEvents, onUnauthorized]);

  useEffect(() => {
    const el = timelineRef.current;
    if (el) {
      el.scrollTop = el.scrollHeight;
    }
  }, [events.length, Object.keys(previews).length]);

  // A tool call and its result are shown as one block.
  const toolResults = useMemo(() => {
    const calls = new Set<string>();
    const results = new Map<string, SessionEvent>();
    for (const ev of events) {
      if (ev.type === 'agent.tool_use' || ev.type === 'agent.mcp_tool_use') calls.add(ev.id);
      const call = answeredCall(ev);
      if ((ev.type === 'agent.tool_result' || ev.type === 'agent.mcp_tool_result') && call) results.set(call, ev);
    }
    return { calls, results };
  }, [events]);

  const answeredToolUseIds = useMemo(() => {
    const set = new Set<string>();
    for (const ev of events) {
      const call = answeredCall(ev);
      if ((ev.type === 'agent.tool_result' || ev.type === 'agent.mcp_tool_result') && call) set.add(call);
      if (ev.type === 'user.tool_confirmation' && typeof ev.tool_use_id === 'string') {
        set.add(ev.tool_use_id);
      }
      if (ev.type === 'user.custom_tool_result' && typeof ev.custom_tool_use_id === 'string') {
        set.add(ev.custom_tool_use_id);
      }
    }
    return set;
  }, [events]);

  const requiresActionIds = useMemo(() => {
    const lastIdle = [...events].reverse().find((e) => e.type === 'session.status_idle');
    const ids = new Set<string>();
    if (lastIdle?.stop_reason?.type === 'requires_action' && Array.isArray(lastIdle.stop_reason.event_ids)) {
      for (const id of lastIdle.stop_reason.event_ids) {
        ids.add(id);
      }
    }
    return ids;
  }, [events]);

  const sendMessage = async (e?: React.FormEvent) => {
    e?.preventDefault();
    const text = prompt.trim();
    if (!text || sending) return;
    const reqKey = `${workspaceEpoch}:${sessionId}`;
    setSending(true);
    setError('');
    try {
      await api.sendSessionEvents(sessionId, [
        { type: 'user.message', content: [{ type: 'text', text }] },
      ]);
      if (reqKey !== activeKeyRef.current) return;
      setPrompt('');
    } catch (err) {
      if (reqKey !== activeKeyRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to send message'));
    } finally {
      if (reqKey === activeKeyRef.current) setSending(false);
    }
  };

  const interrupt = async () => {
    const reqKey = `${workspaceEpoch}:${sessionId}`;
    setError('');
    try {
      await api.sendSessionEvents(sessionId, [{ type: 'user.interrupt' }]);
    } catch (err) {
      if (reqKey !== activeKeyRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to interrupt'));
    }
  };

  const confirmTool = async (toolUseId: string, result: 'allow' | 'deny') => {
    const reqKey = `${workspaceEpoch}:${sessionId}`;
    setError('');
    try {
      await api.sendSessionEvents(sessionId, [
        { type: 'user.tool_confirmation', tool_use_id: toolUseId, result },
      ]);
    } catch (err) {
      if (reqKey !== activeKeyRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to submit confirmation'));
    }
  };

  const submitCustomToolResult = async (customToolUseId: string) => {
    const text = customReplies[customToolUseId] || '';
    const reqKey = `${workspaceEpoch}:${sessionId}`;
    setError('');
    try {
      await api.sendSessionEvents(sessionId, [
        {
          type: 'user.custom_tool_result',
          custom_tool_use_id: customToolUseId,
          content: [{ type: 'text', text }],
        },
      ]);
      if (reqKey !== activeKeyRef.current) return;
      setCustomReplies((prev) => {
        const copy = { ...prev };
        delete copy[customToolUseId];
        return copy;
      });
    } catch (err) {
      if (reqKey !== activeKeyRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to submit tool result'));
    }
  };

  const archiveSession = async () => {
    const reqKey = `${workspaceEpoch}:${sessionId}`;
    try {
      const updated = await api.archiveSession(sessionId);
      if (reqKey !== activeKeyRef.current) return;
      setSession(updated);
    } catch (err) {
      if (reqKey !== activeKeyRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to archive session'));
    }
  };

  const deleteSession = async () => {
    const reqKey = `${workspaceEpoch}:${sessionId}`;
    try {
      await api.deleteSession(sessionId);
      if (reqKey !== activeKeyRef.current) return;
      navigate('/sessions');
    } catch (err) {
      if (reqKey !== activeKeyRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete session'));
    }
  };

  const refreshMeta = useCallback(async () => {
    const reqId = ++metaReqRef.current;
    const reqKey = `${workspaceEpoch}:${sessionId}`;
    try {
      const [sRes, tRes, oRes] = await Promise.all([
        api.getSession(sessionId),
        api.listSessionThreads(sessionId),
        api.listSessionOutcomes(sessionId),
      ]);
      if (reqId !== metaReqRef.current || reqKey !== activeKeyRef.current) return;
      setSession(sRes);
      setThreads(tRes.data || []);
      setOutcomes(oRes.data || sRes.outcome_evaluations || []);
    } catch (err) {
      if (reqId !== metaReqRef.current || reqKey !== activeKeyRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load session metadata'));
    }
  }, [api, sessionId, workspaceEpoch]);

  useEffect(() => {
    void refreshMeta();
  }, [refreshMeta, events.length]);

  const inspectThread = async (tid: string) => {
    const reqId = ++threadReqRef.current;
    const reqKey = `${workspaceEpoch}:${sessionId}`;
    setError('');
    setSelectedThreadId(tid);
    setThreadEvents([]);
    setInspectingThread(true);
    try {
      const res = await api.listThreadEvents(sessionId, tid, 200);
      if (reqId !== threadReqRef.current || reqKey !== activeKeyRef.current) return;
      setThreadEvents(res.data || []);
    } catch (err) {
      if (reqId !== threadReqRef.current || reqKey !== activeKeyRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load thread events'));
    } finally {
      if (reqId === threadReqRef.current && reqKey === activeKeyRef.current) setInspectingThread(false);
    }
  };

  const archiveThread = async (tid: string) => {
    if (actionBusy) return;
    const reqKey = `${workspaceEpoch}:${sessionId}`;
    setError('');
    setActionBusy(true);
    try {
      await api.archiveSessionThread(sessionId, tid);
      if (reqKey !== activeKeyRef.current) return;
      await refreshMeta();
    } catch (err) {
      if (reqKey !== activeKeyRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to archive thread'));
    } finally {
      if (reqKey === activeKeyRef.current) setActionBusy(false);
    }
  };

  const defineOutcome = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!outDesc.trim() || !outRubric.trim() || actionBusy) return;
    const mi = Number(outMaxIter.trim());
    if (!Number.isInteger(mi) || mi < 1 || mi > 20) {
      setError(t('max_iterations must be an integer between 1 and 20.'));
      return;
    }
    const reqKey = `${workspaceEpoch}:${sessionId}`;
    setError('');
    setActionBusy(true);
    try {
      await api.sendSessionEvents(sessionId, [{
        type: 'user.define_outcome',
        description: outDesc.trim(),
        rubric: { type: 'text', content: outRubric.trim() },
        max_iterations: mi,
      }]);
      if (reqKey !== activeKeyRef.current) return;
      setOutDesc('');
      setOutRubric('');
      await refreshMeta();
    } catch (err) {
      if (reqKey !== activeKeyRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to define outcome'));
    } finally {
      if (reqKey === activeKeyRef.current) setActionBusy(false);
    }
  };

  const updateBudget = async (remove = false) => {
    if (actionBusy) return;
    setError('');
    try {
      let budgetPayload: BudgetLimit | null = null;
      if (!remove) {
        if (!session?.budget) {
          setError(t('This session was created without a budget, and one cannot be added later.'));
          return;
        }
        const tokStr = budgetTokInput.trim();
        const secStr = budgetSecInput.trim();
        const usdStr = listCost ? budgetUsdInput.trim() : '';
        if (!tokStr && !secStr && !usdStr) {
          setError(t('Fill in at least one budget field.'));
          return;
        }
        const limitObj: BudgetLimit = { type: 'limit' };
        if (tokStr) {
          const bTok = Number(tokStr);
          if (!Number.isInteger(bTok) || bTok <= 0) {
            setError(t('max_tokens must be a positive integer.'));
            return;
          }
          limitObj.max_tokens = bTok;
        }
        if (secStr) {
          const bSec = Number(secStr);
          if (!Number.isFinite(bSec) || bSec <= 0) {
            setError(t('max_active_seconds must be a positive number.'));
            return;
          }
          limitObj.max_active_seconds = bSec;
        }
        if (usdStr) {
          const bUsd = Number(usdStr);
          if (!Number.isFinite(bUsd) || bUsd <= 0) {
            setError(t('max USD must be a positive amount.'));
            return;
          }
          limitObj.max_list_cost = { amount: usdStr, currency: 'USD' };
        }
        budgetPayload = limitObj;
      }
      const reqKey = `${workspaceEpoch}:${sessionId}`;
      setActionBusy(true);
      const updated = await api.updateSession(sessionId, { budget: budgetPayload });
      if (reqKey !== activeKeyRef.current) return;
      setSession(updated);
      setBudgetTokInput('');
      setBudgetSecInput('');
      setBudgetUsdInput('');
    } catch (err) {
      if (`${workspaceEpoch}:${sessionId}` === activeKeyRef.current) {
        setError(err instanceof APIRequestError ? err.message : t('Failed to update budget'));
      }
    } finally {
      if (`${workspaceEpoch}:${sessionId}` === activeKeyRef.current) setActionBusy(false);
    }
  };

  const isTerminated = !session || session.status === 'terminated' || !!session.archived_at;
  // What the session has cost; none while its model has no price, and then no cost budget either.
  const listCost = session?.usage?.list_cost || null;

  return (
    <div className={activeTab === 'timeline' ? 'session-layout' : ''} data-testid="session-page">
      <PageHead
        title={session?.title || sessionId}
        onBack={() => navigate('/sessions')}
        under={
          <>
            <IdChip id={sessionId} />
            {session && (
              <span data-testid="session-status-badge" className={`pill pill-${session.status}`}>
                {STATUS_LABEL[session.status] ?? session.status}
              </span>
            )}
            {streamLost && (
              <span className="pill pill-idle" data-testid="sse-status">{t('Reconnecting…')}</span>
            )}
            {session?.agent && <span>{session.agent.name}</span>}
          </>
        }
      >
          {session?.status === 'running' && (
            <button type="button" data-testid="btn-interrupt-session" className="btn" onClick={() => void interrupt()}>
              {t('Interrupt')}
            </button>
          )}
          <button
            type="button"
            data-testid="btn-session-advanced"
            className="btn"
            aria-expanded={advanced}
            onClick={() => {
              setAdvanced(!advanced);
              setActiveTab('timeline');
            }}
          >
            <Icon name={advanced ? 'up' : 'down'} />
            {t('Advanced')}
          </button>
          <RowActions
            testId="session-actions"
            actions={[
              !session?.archived_at && { label: t('Archive'), icon: 'archive', testId: 'btn-archive-current-session', onClick: () => void archiveSession() },
              { label: t('Delete'), icon: 'trash', danger: true, testId: 'btn-delete-current-session', onClick: () => void deleteSession() },
            ]}
          />
      </PageHead>

      {advanced && (
        <div className="row-gap" data-testid="session-attachments" style={{ marginBottom: 12, flexWrap: 'wrap' }}>
          {session?.agent && <span className="badge is-mono">{t('agent: {name} v{version}', { name: session.agent.name || session.agent.id, version: session.agent.version })}</span>}
          {session?.environment_id && <span className="badge is-mono">{t('environment: {id}', { id: session.environment_id })}</span>}
          {session?.parent_session_id && <span className="badge is-mono">{t('parent={id}', { id: session.parent_session_id })}</span>}
          {(session?.resources || []).map((r) =>
            r.type === 'memory_store' ? (
              <span key={r.id} className="badge is-mono" title={r.memory_store_id}>
                {t('memory ({access}): {path}', { access: ACCESS_LABEL[r.access] ?? r.access, path: r.mount_path })}
              </span>
            ) : r.type === 'github_repository' ? (
              <span key={r.id} className="badge is-mono" title={r.url}>
                {t('git: {path}', { path: r.mount_path })}
              </span>
            ) : (
              <span key={r.id} className="badge is-mono" title={r.file_id}>
                {t('file: {path}', { path: r.mount_path })}
              </span>
            ),
          )}
          {(session?.vault_ids || []).map((vid) => (
            <span key={vid} className="badge is-mono">
              {t('vault: {id}', { id: vid })}
            </span>
          ))}
        </div>
      )}

      {error && <div className="alert alert-error">{error}</div>}

      {advanced && (
        <div style={{ marginBottom: 12 }}>
          <Tabs
            value={activeTab}
            onChange={setActiveTab}
            tabs={[
              { id: 'timeline', label: t('Timeline'), testId: 'tab-btn-timeline' },
              { id: 'threads', label: t('Threads ({n})', { n: threads.length }), testId: 'tab-btn-threads' },
              { id: 'outcomes', label: t('Outcomes ({n})', { n: outcomes.length }), testId: 'tab-btn-outcomes' },
              { id: 'budget', label: t('Budget & Stats'), testId: 'tab-btn-budget' },
              { id: 'trace', label: t('Trace & Map'), testId: 'tab-btn-trace' },
            ]}
          />
        </div>
      )}

      {activeTab === 'trace' && (
        <div data-testid="tab-trace" style={{ marginBottom: 14 }}>
          <DistributedTraceView
            sessionId={sessionId}
            isRunning={session?.status === 'running'}
            navigate={navigate}
          />
        </div>
      )}

      {activeTab === 'threads' && (
        <div className="timeline" data-testid="tab-threads">
          <div className="table-wrap">
            <table>
              <thead>
                <tr><th>{t('Thread ID')}</th><th>{t('Parent')}</th><th>{t('Status')}</th><th>{t('Active (s)')}</th><th>{t('Tokens (in/out)')}</th><th /></tr>
              </thead>
              <tbody>
                {threads.length === 0 && (
                  <tr><td colSpan={6} className="empty-state">{t('No threads yet.')}</td></tr>
                )}
                {threads.map((th) => (
                  <tr key={th.id} data-testid={`thread-row-${th.id}`}>
                    <td className="mono">{th.id}</td>
                    <td className="mono">{th.parent_thread_id || '—'}</td>
                    <td><span className={`pill pill-${th.status === 'terminated' ? 'terminated' : th.status === 'running' ? 'running' : 'idle'}`}>{STATUS_LABEL[th.status] ?? th.status}</span></td>
                    <td className="mono">{(th.stats?.active_seconds ?? 0).toFixed(2)}</td>
                    <td className="mono">{th.usage ? `${th.usage.input_tokens ?? 0} / ${th.usage.output_tokens ?? 0}` : '0 / 0'}</td>
                    <td>
                      <div className="row-gap">
                        <button type="button" className="btn btn-sm" data-testid={`btn-inspect-thread-${th.id}`} disabled={inspectingThread && selectedThreadId === th.id} onClick={() => void inspectThread(th.id)}>{t('Events')}</button>
                        {th.id !== 'main' && th.status === 'idle' && (
                          <button type="button" className="btn btn-sm" data-testid={`btn-archive-thread-${th.id}`} onClick={() => void archiveThread(th.id)}>{t('Archive')}</button>
                        )}
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {selectedThreadId && (
            <div style={{ marginTop: 12 }} data-testid="thread-events-viewer">
              <div className="row-gap" style={{ justifyContent: 'space-between', marginBottom: 6 }}>
                <strong className="mono">{selectedThreadId}</strong>
                <button type="button" className="btn btn-sm" onClick={() => setSelectedThreadId(null)}>{t('Close')}</button>
              </div>
              <pre className="pre-box">{JSON.stringify(threadEvents, null, 2)}</pre>
            </div>
          )}
        </div>
      )}

      {activeTab === 'outcomes' && (
        <div className="timeline" data-testid="tab-outcomes">
          {canEdit && (
          <form onSubmit={defineOutcome} style={{ marginBottom: 16 }}>
            <div className="field">
              <label>{t('Description')}</label>
              <input data-testid="outcome-description" className="input" value={outDesc} onChange={(e) => setOutDesc(e.target.value)} />
            </div>
            <div className="field">
              <label>{t('Rubric')}</label>
              <textarea data-testid="outcome-rubric" className="textarea" value={outRubric} onChange={(e) => setOutRubric(e.target.value)} />
            </div>
            <div className="row-gap">
              <input data-testid="outcome-max-iter" className="input" style={{ width: 90 }} type="number" min="1" max="20" value={outMaxIter} onChange={(e) => setOutMaxIter(e.target.value)} />
              <button type="submit" data-testid="btn-define-outcome" className="btn btn-primary" disabled={isTerminated || actionBusy || !outDesc.trim() || !outRubric.trim()}>{t('Define Outcome')}</button>
            </div>
          </form>
          )}
          {outcomes.length === 0 ? (
            <div className="empty-state">{t('No outcomes yet.')}</div>
          ) : (
            outcomes.map((oc) => (
              <div key={oc.outcome_id} className="msg-tool" data-testid={`outcome-card-${oc.outcome_id}`}>
                <div className="row-gap" style={{ justifyContent: 'space-between' }}>
                  <span><strong>{oc.outcome_id}</strong> · <span className={`pill ${oc.result === 'satisfied' ? 'pill-success' : oc.result === 'failed' || oc.result === 'max_iterations_reached' ? 'pill-terminated' : 'pill-idle'}`}>{OUTCOME_RESULT_LABEL[oc.result] ?? oc.result}</span></span>
                  <span className="mono">{t('iter {n} / {max}', { n: oc.iteration, max: oc.max_iterations ?? 3 })}</span>
                </div>
                <div style={{ marginTop: 6 }}>{oc.description}</div>
                {oc.explanation && <pre className="pre-box" style={{ marginTop: 6 }}>{oc.explanation}</pre>}
              </div>
            ))
          )}
        </div>
      )}

      {activeTab === 'budget' && (
        <div className="timeline" data-testid="tab-budget">
          <div className="msg-tool">
            <div><strong>{t('Active Seconds:')}</strong> {(session?.stats?.active_seconds ?? 0).toFixed(2)}s · <strong>{t('Duration:')}</strong> {(session?.stats?.duration_seconds ?? 0).toFixed(1)}s · <strong>{t('Cost:')}</strong> <span data-testid="session-list-cost">{listCost ? `$${Number(listCost.amount).toFixed(4)}` : '—'}</span></div>
            <div className="mono" style={{ marginTop: 6, overflowWrap: 'anywhere' }}>
              <strong>{t('Usage:')}</strong> {JSON.stringify(session?.usage || {})}
            </div>
            <div className="mono" style={{ marginTop: 6, overflowWrap: 'anywhere' }} data-testid="session-budget-json">
              <strong>{t('Budget:')}</strong> {session?.budget ? JSON.stringify(session.budget) : t('none (cannot be added later)')}
            </div>
          </div>
          {canEdit && (
          <div style={{ marginTop: 12 }}>
            <div className="row-gap" style={{ gap: 8 }}>
              <input data-testid="update-budget-tokens" disabled={isTerminated || actionBusy || !session?.budget} className="input" type="number" min="1" placeholder={t('new max_tokens')} value={budgetTokInput} onChange={(e) => setBudgetTokInput(e.target.value)} />
              <input data-testid="update-budget-seconds" disabled={isTerminated || actionBusy || !session?.budget} className="input" type="number" min="0" step="any" placeholder={t('new max_active_seconds')} value={budgetSecInput} onChange={(e) => setBudgetSecInput(e.target.value)} />
              <input data-testid="update-budget-usd" disabled={isTerminated || actionBusy || !session?.budget || !listCost} className="input" type="number" min="0" step="any" placeholder={t('new max USD')} value={listCost ? budgetUsdInput : ''} onChange={(e) => setBudgetUsdInput(e.target.value)} />
              <button type="button" data-testid="btn-update-budget" className="btn btn-primary" disabled={isTerminated || actionBusy || !session?.budget} onClick={() => void updateBudget(false)}>{t('Raise Budget')}</button>
              <button type="button" data-testid="btn-remove-budget" className="btn btn-danger" disabled={isTerminated || actionBusy || !session?.budget} onClick={() => void updateBudget(true)}>{t('Remove Budget')}</button>
            </div>
          </div>
          )}
        </div>
      )}

      {activeTab === 'timeline' && (
      <div ref={timelineRef} className="timeline" data-testid="session-timeline">
        {events.length === 0 && Object.keys(previews).length === 0 ? (
          <div className="empty-state">{t('No events yet')}</div>
        ) : (
          events.map((ev, idx) => {
            const key = ev.id || `${ev.type}-${idx}`;
            if (ev.type === 'user.message') {
              const blocks = Array.isArray(ev.content) ? ev.content : [];
              return (
                <div key={key} className="msg msg-user" data-testid="event-user-message">
                  <div style={{ whiteSpace: 'pre-wrap' }}>{renderTextBlocks(blocks.filter((blk) => !imageSource(blk)))}</div>
                  {blocks.map(imageSource).filter(Boolean).map((src, i) => (
                    <img key={i} className="msg-image" src={src} alt="" />
                  ))}
                </div>
              );
            }
            if (ev.type === 'agent.message') {
              return (
                <div key={key} className="msg msg-agent" data-testid="event-agent-message">
                  <div className="msg-who">{session?.agent?.name || t('Agent')}</div>
                  <Markdown text={renderTextBlocks(ev.content)} />
                </div>
              );
            }
            if (ev.type === 'agent.thinking') {
              return (
                <details key={key} className="msg-tool">
                  <summary style={{ cursor: 'pointer', fontWeight: 600 }}>{t('Thinking')}</summary>
                  <pre className="pre-box">{ev.thinking || t('(redacted)')}</pre>
                </details>
              );
            }
            if (ev.type === 'agent.tool_use' || ev.type === 'agent.mcp_tool_use') {
              const needsConfirm =
                !answeredToolUseIds.has(ev.id) &&
                (ev.evaluated_permission === 'ask' || requiresActionIds.has(ev.id));
              const result = toolResults.results.get(ev.id);
              const call = toolCallView(ev.input);
              return (
                <div key={key} className="msg-tool" data-testid={`event-tool-use-${ev.name || 'tool'}`}>
                  <div className="row-gap" style={{ justifyContent: 'space-between' }}>
                    <span className="mono"><strong>{ev.name}</strong>{call.target ? ` ${call.target}` : ''}</span>
                    {result?.is_error && <span className="pill pill-terminated">{t('error')}</span>}
                  </div>
                  {call.body !== undefined && <pre className="pre-box">{call.body}</pre>}
                  {result && (
                    <pre className="pre-box pre-output" data-testid="event-tool-result">{renderTextBlocks(result.content) || t('(no output)')}</pre>
                  )}
                  {needsConfirm && (
                    <div className="row-gap" style={{ marginTop: 10 }}>
                      <button
                        type="button"
                        data-testid={`btn-allow-${ev.id}`}
                        className="btn btn-sm btn-primary"
                        onClick={() => void confirmTool(ev.id, 'allow')}
                      >
                        {t('Allow')}
                      </button>
                      <button
                        type="button"
                        data-testid={`btn-deny-${ev.id}`}
                        className="btn btn-sm btn-danger"
                        onClick={() => void confirmTool(ev.id, 'deny')}
                      >
                        {t('Deny')}
                      </button>
                    </div>
                  )}
                </div>
              );
            }
            if (ev.type === 'agent.custom_tool_use') {
              const pending = !answeredToolUseIds.has(ev.id);
              return (
                <div key={key} className="msg-tool" data-testid={`event-custom-tool-${ev.name || 'custom'}`}>
                  <div className="row-gap" style={{ justifyContent: 'space-between' }}>
                    <strong>{tn('Custom Tool Request: {name}', { name: <span className="mono">{ev.name}</span> })}</strong>
                    <span className="mono" style={{ color: 'var(--ink-muted)' }}>{ev.id}</span>
                  </div>
                  <pre className="pre-box">{JSON.stringify(ev.input || {}, null, 2)}</pre>
                  {pending && canEdit && (
                    <div className="row-gap" style={{ marginTop: 10 }}>
                      <input
                        data-testid={`custom-tool-reply-${ev.id}`}
                        className="input"
                        placeholder={t('Result (JSON or text)')}
                        value={customReplies[ev.id] || ''}
                        onChange={(e) => setCustomReplies((prev) => ({ ...prev, [ev.id]: e.target.value }))}
                      />
                      <button
                        type="button"
                        className="btn btn-sm btn-primary"
                        onClick={() => void submitCustomToolResult(ev.id)}
                      >
                        {t('Submit Result')}
                      </button>
                    </div>
                  )}
                </div>
              );
            }
            if (ev.type === 'agent.tool_result' || ev.type === 'agent.mcp_tool_result') {
              const call = answeredCall(ev);
              if (call && toolResults.calls.has(call)) return null;
              return (
                <div key={key} className="msg-tool" data-testid="event-tool-result">
                  <div className="row-gap" style={{ justifyContent: 'space-between' }}>
                    <span>
                      <strong>{t('Tool Result')}</strong>{' '}
                      <span className={`pill ${ev.is_error ? 'pill-terminated' : 'pill-success'}`}>
                        {ev.is_error ? t('error') : t('ok')}
                      </span>
                    </span>
                    <span className="mono" style={{ color: 'var(--ink-muted)' }}>{call}</span>
                  </div>
                  <pre className="pre-box">{renderTextBlocks(ev.content)}</pre>
                </div>
              );
            }
            if (ev.type === 'session.error') {
              return (
                <div key={key} className="alert alert-error" style={{ marginBottom: 0 }}>
                  <span>
                    <strong>{t('Session Error ({type}):', { type: ev.error?.type || 'error' })}</strong> {ev.error?.message || t('Unknown error')}
                  </span>
                </div>
              );
            }
            if (ev.type === 'session.status_running' || ev.type === 'session.status_idle' || ev.type === 'session.status_terminated') {
              // The header shows the status; the timeline only marks a turn that did not end normally.
              const reason = ev.stop_reason?.type;
              if (ev.type === 'session.status_running' || (ev.type === 'session.status_idle' && (!reason || reason === 'end_turn'))) return null;
              return (
                <div key={key} className="msg-note">
                  {ev.type === 'session.status_terminated' ? t('Session terminated') : t('Stopped: {reason}', { reason: STOP_REASON_LABEL[String(reason)] ?? String(reason).replace(/_/g, ' ') })}
                </div>
              );
            }
            if (ev.type === 'session.model_switched') {
              return (
                <div key={key} className="msg-note" data-testid="event-model-switched">
                  {t('{model} failed, switched to {fallback}', { model: ev.model?.id ?? '', fallback: ev.fallback_model?.id ?? '' })}
                  {ev.error?.message ? `: ${ev.error.message}` : ''}
                </div>
              );
            }
            if (ev.type === 'system.message') {
              // A notice the server wrote as one plain text is shown in the reader's language when it is a known one.
              const notice = typeof ev.text === 'string' ? ev.text : Array.isArray(ev.content) && ev.content.length === 1 && typeof ev.content[0]?.text === 'string' ? ev.content[0].text : null;
              return <div key={key} className="msg-note">{notice !== null ? t(notice) : renderTextBlocks(ev.content)}</div>;
            }
            return (
              <details key={key} className="msg-tool msg-raw">
                <summary className="mono">{ev.type}</summary>
                <pre className="pre-box">{JSON.stringify(ev, null, 2)}</pre>
              </details>
            );
          })
        )}

        {Object.values(previews).map((p) => (
          <div key={p.id} className="msg msg-agent" style={{ opacity: 0.85 }}>
            <div className="msg-who">{p.type === 'agent.thinking' ? t('Thinking…') : session?.agent?.name || t('Agent')}</div>
            {p.type === 'agent.thinking' ? <div style={{ whiteSpace: 'pre-wrap' }}>{p.text || '…'}</div> : <Markdown text={p.text || '…'} />}
          </div>
        ))}
      </div>
      )}

      {activeTab === 'timeline' && canEdit && (
      <form className="composer" onSubmit={sendMessage}>
        <textarea
          aria-label={t('Message input')}
          data-testid="session-composer"
          className="textarea"
          disabled={isTerminated || sending}
          placeholder={isTerminated ? t('Session is archived or terminated.') : t('Enter to send, Shift+Enter for a new line')}
          value={prompt}
          onChange={(e) => setPrompt(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === 'Enter' && !e.shiftKey) {
              e.preventDefault();
              void sendMessage();
            }
          }}
        />
        <button
          type="submit"
          data-testid="btn-send-message"
          className="btn btn-primary"
          disabled={isTerminated || sending || !prompt.trim()}
        >
          {sending ? t('Sending...') : t('Send')}
        </button>
      </form>
      )}
    </div>
  );
};

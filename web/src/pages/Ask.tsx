import { useState } from "react";
import { useMutation, useQuery } from "@tanstack/react-query";
import { api } from "../api/client";
import type { AIInfo, AskAnswer } from "../api/types";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel } from "../components/common";
import { Markdown } from "../components/Markdown";
import { Evidence } from "./Incidents";
import { askStopNote, toolInputSummary } from "../lib/ask";

const EXAMPLES = [
  "Why did payments fail in the last hour?",
  "Which service got slower today, and since when?",
  "What changed before the most recent incident?",
];

interface Turn {
  q: string;
  a?: AskAnswer;
  error?: unknown;
}

/** "Ask your data": questions answered by Claude with read-only queries. */
export function AskPage() {
  const ai = useQuery({
    queryKey: ["ai-info"],
    queryFn: () => api.get<AIInfo>("/ai"),
    staleTime: 10 * 60_000,
  });
  const [q, setQ] = useState("");
  const [turns, setTurns] = useState<Turn[]>([]);
  const ask = useMutation({
    mutationFn: (question: string) => api.post<AskAnswer>("/ask", { question }),
    onMutate: (question) => setTurns((t) => [{ q: question }, ...t].slice(0, 10)),
    onSuccess: (a, question) =>
      setTurns((t) => t.map((x, i) => (i === 0 && x.q === question ? { ...x, a } : x))),
    onError: (error, question) =>
      setTurns((t) => t.map((x, i) => (i === 0 && x.q === question ? { ...x, error } : x))),
  });
  const submit = (text: string) => {
    const question = text.trim();
    if (question && !ask.isPending) ask.mutate(question);
  };

  if (ai.isPending) return <Page title="Ask" noTime children={<Loading />} />;
  if (!ai.data?.enabled)
    return (
      <Page title="Ask" noTime>
        <Empty>
          Ask your data is off. An administrator can enable it with <code>server.ai.enabled</code> and an
          Anthropic API key; questions and the data needed to answer them are then sent to Anthropic.
        </Empty>
      </Page>
    );

  return (
    <Page title="Ask" noTime>
      <Panel
        title="Ask a question about your services"
        sub={`answered by ${ai.data.model} from read-only queries`}
      >
        <form
          className="ask-form"
          onSubmit={(e) => {
            e.preventDefault();
            submit(q);
          }}
        >
          <textarea
            className="input"
            rows={2}
            maxLength={1000}
            placeholder="e.g. why did payments fail at 3pm?"
            value={q}
            onChange={(e) => setQ(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.shiftKey) {
                e.preventDefault();
                submit(q);
              }
            }}
          />
          <button className="btn primary" disabled={ask.isPending || !q.trim()}>
            {ask.isPending ? "Thinking…" : "Ask"}
          </button>
        </form>
        <div className="ev-row">
          {EXAMPLES.map((ex) => (
            <button key={ex} className="btn" disabled={ask.isPending} onClick={() => setQ(ex)}>
              {ex}
            </button>
          ))}
        </div>
        <div className="faint" style={{ marginTop: 8 }}>
          The question and the data the model looks up (service names, log lines, span names) are sent to
          Anthropic. Answers can be wrong: check the linked evidence.
        </div>
      </Panel>
      {turns.map((t, i) => (
        <Panel key={turns.length - i} title={<span className="ask-q">{t.q}</span>}>
          {t.error ? (
            <ErrorBox error={t.error} />
          ) : !t.a ? (
            <Loading label="Looking at your data" />
          ) : (
            <AnswerView a={t.a} />
          )}
        </Panel>
      ))}
    </Page>
  );
}

function AnswerView({ a }: { a: AskAnswer }) {
  const note = askStopNote(a);
  return (
    <div className="ask-answer">
      <Markdown text={a.answer} />
      {note && <div className="faint">{note}</div>}
      {a.links.length > 0 && (
        <div className="ev-row">
          {a.links.map((l, i) => (
            <Evidence key={i} link={l} />
          ))}
        </div>
      )}
      <details className="ask-tools">
        <summary className="faint">
          {a.tool_calls.length} quer{a.tool_calls.length === 1 ? "y" : "ies"} · {a.steps} step
          {a.steps === 1 ? "" : "s"} · {a.tokens.toLocaleString()} tokens · {a.model}
        </summary>
        <ol>
          {a.tool_calls.map((c, i) => (
            <li key={i}>
              <span className="mono">{c.name}</span>{" "}
              <span className="mono faint">{toolInputSummary(c.input)}</span>
              {c.error ? <span className="err"> — {c.error}</span> : null}
            </li>
          ))}
        </ol>
      </details>
    </div>
  );
}

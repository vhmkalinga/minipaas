import { useEffect, useRef, useState } from "react";
import { stream } from "./api";

/** A live log pane: streams `path` over SSE and keeps the view pinned to the bottom. */
export function LogView({ path, empty, onDone }: { path: string; empty: string; onDone?: (s: string) => void }) {
  const [lines, setLines] = useState<string[]>([]);
  const [state, setState] = useState<"streaming" | "done" | "error">("streaming");
  const [error, setError] = useState("");
  const box = useRef<HTMLDivElement>(null);
  const pinned = useRef(true);
  const done = useRef(onDone);
  done.current = onDone;

  useEffect(() => {
    setLines([]);
    setState("streaming");
    setError("");
    pinned.current = true;
    const ctl = new AbortController();
    let pending: string[] = [];
    // Batch lines per animation frame: builds can print thousands at once.
    let raf = 0;
    const flush = () => {
      raf = 0;
      const batch = pending;
      pending = [];
      setLines((prev) => {
        const next = prev.concat(batch);
        return next.length > 5000 ? next.slice(next.length - 5000) : next;
      });
    };
    stream(
      path,
      (l) => {
        pending.push(l);
        if (!raf) raf = requestAnimationFrame(flush);
      },
      (s) => {
        setState("done");
        done.current?.(s);
      },
      ctl.signal,
    ).catch((e) => {
      if (!ctl.signal.aborted) {
        setState("error");
        setError(String(e.message ?? e));
      }
    });
    return () => {
      ctl.abort();
      cancelAnimationFrame(raf);
    };
  }, [path]);

  useEffect(() => {
    const el = box.current;
    if (el && pinned.current) el.scrollTop = el.scrollHeight;
  }, [lines]);

  return (
    <div className="log-wrap">
      <div
        className="log"
        ref={box}
        onScroll={(e) => {
          const el = e.currentTarget;
          pinned.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
        }}
      >
        {lines.length === 0 && state !== "streaming" && !error && <div className="log-empty">{empty}</div>}
        {lines.map((l, i) => (
          <div key={i} className={l.startsWith("-----> ") ? "log-line log-step" : "log-line"}>
            {l || " "}
          </div>
        ))}
        {error && <div className="log-line log-err">{error}</div>}
      </div>
      <div className="log-foot">
        {state === "streaming" ? (
          <span className="live-dot">streaming</span>
        ) : state === "done" ? (
          <span className="muted">end of log · {lines.length} lines</span>
        ) : (
          <span className="err-text">stream error</span>
        )}
      </div>
    </div>
  );
}

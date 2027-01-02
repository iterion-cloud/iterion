import { useEffect, useState } from "react";
import { useParams } from "wouter";
import { ApiError } from "@/api/client";
import { memoryDocumentURL, readMemoryDocument } from "@/api/memory";
import { useAuth } from "@/auth/AuthContext";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Spinner } from "@/components/ui/Spinner";
import { findTeamGrant } from "@/hooks/useTenantSubject";

type Target = { team: string; space: string; path: string };

export default function MemoryDocumentPage() {
  const { id, space, "*": path } = useParams<{ id: string; space: string; "*": string }>();
  if (!id || !space || !path || !memoryDocumentURL(id, { name: space, visibility: "org" }, path)) {
    return <InlineBanner tone="warning" title="Invalid document link">Ask the sender for a new team link.</InlineBanner>;
  }
  // Start with an empty reader on every navigation. Never show the previous
  // team's document under a new heading, even for one render.
  return <Reader key={JSON.stringify([id, space, path])} team={id} space={space} path={path} />;
}

type Result = { body: string } | { error: string };

function Reader({ team, space, path }: Target) {
  const { orgs } = useAuth();
  const grant = findTeamGrant(orgs, team);
  const [result, setResult] = useState<Result | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    void readMemoryDocument(team, { name: space, visibility: "org" }, path, signal).then(
      (body) => {
        if (!signal.aborted) setResult({ body });
      },
      (error: unknown) => {
        if (signal.aborted) return;
        const status = error instanceof ApiError ? error.status : 0;
        setResult({ error: status === 403 ? "Your account cannot read this team's memory."
          : status === 404 ? "This document was not found in the linked team."
          : "Could not load the document. Check your connection and try again." });
      },
    );
    return () => controller.abort();
  }, [team, space, path]);

  return (
    <article className="h-full overflow-auto mx-auto max-w-3xl space-y-4 p-6">
      <header className="space-y-2">
        <p className="text-sm text-fg-muted break-words">
          Shared memory · {grant ? grant.org.org_name + " / " + grant.team.team_name : team} · {space}
        </p>
        <h1 className="text-xl font-semibold break-words">{path}</h1>
      </header>
      {!result ? <Spinner label="Loading document" />
        : "error" in result ? <InlineBanner tone="warning" title="Document unavailable">{result.error}</InlineBanner>
        : <pre className="whitespace-pre-wrap break-words rounded border border-border-subtle bg-surface-1 p-4 text-sm leading-relaxed">
            {result.body || "Empty document"}
          </pre>}
    </article>
  );
}

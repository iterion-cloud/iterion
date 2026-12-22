// The implicit half of the dock's context: what is visible right now.
// Whether an empty conversation accepts that candidate is conversation
// state, owned by AssistantProvider; route state must not leak a dismissal
// from one conversation into another.

import { useMemo } from "react";
import { useLocation, useSearch } from "wouter";

import { useCardPath } from "@/views/PipelineBoard/cardRoute";

import {
  pageContextSnapshot,
  useRegisteredAssistantPageContext,
  type AssistantPageContextSnapshot,
} from "./pageContext";
import { referenceForRoute, type TypedReference } from "./routeReference";

export interface RouteReferenceState {
  reference: TypedReference | null;
  // Structured description of the visible page. It has an automatic route
  // floor and merges any state registered by the current view.
  page: AssistantPageContextSnapshot | null;
}

export function useRouteReference(): RouteReferenceState {
  const [location] = useLocation();
  const { encodedId } = useCardPath();
  // The card page reads the original id segment. Give the reference parser
  // the same input so a literal "%2D" cannot point at a different run.
  const path = location.startsWith("/pipelines/cards/")
    ? location.replace(/\/[^/]+(\/?)$/, (_, slash) => `/${encodedId}${slash}`)
    : location;
  const search = useSearch();
  const contribution = useRegisteredAssistantPageContext();

  const routeReference = useMemo(
    () => referenceForRoute(path, search),
    [path, search],
  );
  const reference = contribution?.reference ?? routeReference;
  const page = useMemo(
    () => pageContextSnapshot(path, reference, contribution),
    [path, reference, contribution],
  );

  return {
    reference,
    page,
  };
}

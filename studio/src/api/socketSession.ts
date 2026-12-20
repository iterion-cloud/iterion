import { useSyncExternalStore } from "react";

// A standing close during replacement belongs to the retired session.
// Disconnect before answering so it cannot mark a live run as lost.
// A generation change also catches a delivery faster than a React render.
const listeners = new Set<() => void>();
let pending = 0;
let version = 0;

export function pauseSockets() {
  pending++;
  for (const listener of listeners) listener();
  return () => {
    pending--;
    version++;
    for (const listener of listeners) listener();
  };
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

export function useSocketSession() {
  return useSyncExternalStore(subscribe, () => pending ? null : version);
}

import { useLocation, useSearch } from "wouter";

/**
 * useDrill opens a page within a page and keeps it in the address, so that the
 * browser goes back out of it. It returns what is open, and the address that opens
 * another, or none.
 */
export function useDrill(param: string, inner: string[] = []): { open: string | null; href: (id: string | null) => string } {
  const [path] = useLocation();
  const search = useSearch();
  return {
    open: new URLSearchParams(search).get(param),
    href: (id) => {
      const next = new URLSearchParams(search);
      for (const p of [param, ...inner]) next.delete(p);
      if (id) next.set(param, id);
      const s = next.toString();
      return s ? `${path}?${s}` : path;
    },
  };
}

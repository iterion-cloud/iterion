import type { ReactNode } from "react";
import { ChevronLeftIcon } from "@radix-ui/react-icons";
import { Link } from "wouter";

/** Back leads out of a page that opened within another. */
export function Back({ href, children }: { href: string; children: ReactNode }) {
  return (
    <Link href={href} className="inline-flex items-center gap-1 text-xs text-fg-muted underline-offset-2 hover:underline">
      <ChevronLeftIcon aria-hidden /> {children}
    </Link>
  );
}

import type { ComponentChildren, RefObject } from 'preact';
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks';
import { Icon } from './Icon';
import '../styles/features/carousel.css';

const OVERFLOW_EPSILON = 1;

export function preventFocusSteal(event: MouseEvent): void {
  event.preventDefault();
}

export function revealTile(tile: HTMLLIElement | null, inline: ScrollLogicalPosition = 'nearest') {
  tile?.scrollIntoView?.({ block: 'nearest', inline });
}

function revealKeyboardFocus({ target }: FocusEvent) {
  const button = target as HTMLElement;
  if (button.matches(':focus-visible')) revealTile(button.closest('li'));
}

function ScrollButton({
  direction,
  controls,
  label,
  buttonRef,
  onClick,
}: {
  direction: 'prev' | 'next';
  controls: string;
  label: string;
  buttonRef: RefObject<HTMLButtonElement | null>;
  onClick: () => void;
}) {
  const prev = direction === 'prev';
  return (
    <button
      ref={buttonRef}
      type="button"
      class={`att-scroll-btn is-${direction}`}
      aria-label={`${prev ? 'Previous' : 'Next'} ${label.toLowerCase()}`}
      aria-controls={controls}
      onMouseDown={preventFocusSteal}
      onClick={onClick}
    >
      <Icon name={prev ? 'chevron-left' : 'chevron-right'} />
    </button>
  );
}

export function Carousel({
  strip,
  id,
  label,
  count,
  fallbackFocus,
  children,
}: {
  strip: RefObject<HTMLUListElement | null>;
  id: string;
  label: string;
  count: number;
  fallbackFocus?: RefObject<HTMLElement | null>;
  children: ComponentChildren;
}) {
  const prevBtn = useRef<HTMLButtonElement>(null);
  const nextBtn = useRef<HTMLButtonElement>(null);
  const [overflow, setOverflow] = useState({ prev: false, next: false });
  const pendingNavFocus = useRef<'prev' | 'next' | null>(null);
  const previousCount = useRef(count);

  const syncOverflow = useCallback(() => {
    const list = strip.current;
    if (!list) return;
    const prev = list.scrollLeft > OVERFLOW_EPSILON;
    const next = list.scrollLeft + list.clientWidth < list.scrollWidth - OVERFLOW_EPSILON;
    if (!prev && document.activeElement === prevBtn.current) pendingNavFocus.current = 'next';
    else if (!next && document.activeElement === nextBtn.current) pendingNavFocus.current = 'prev';
    setOverflow((current) =>
      current.prev === prev && current.next === next ? current : { prev, next },
    );
  }, [strip]);

  useEffect(() => {
    const list = strip.current;
    if (!list) return;
    if (typeof ResizeObserver === 'undefined') {
      window.addEventListener('resize', syncOverflow);
      return () => window.removeEventListener('resize', syncOverflow);
    }
    const observer = new ResizeObserver(syncOverflow);
    observer.observe(list);
    return () => observer.disconnect();
  }, [strip, syncOverflow]);

  useLayoutEffect(() => {
    const target = pendingNavFocus.current;
    if (!target) return;
    pendingNavFocus.current = null;
    const button = target === 'prev' ? prevBtn.current : nextBtn.current;
    (button ?? fallbackFocus?.current)?.focus({ preventScroll: true });
  }, [overflow.prev, overflow.next, fallbackFocus]);

  useLayoutEffect(() => {
    const list = strip.current;
    if (!list) return;
    if (count > previousCount.current) list.scrollLeft = list.scrollWidth;
    previousCount.current = count;
  }, [count, strip]);

  useLayoutEffect(syncOverflow);

  const scrollStrip = (direction: -1 | 1) => {
    const list = strip.current!;
    list.scrollBy({
      left: direction * list.clientWidth * 0.75,
      behavior: matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth',
    });
  };
  return (
    <div
      class={`attachments-viewport${overflow.prev ? ' can-scroll-prev' : ''}${overflow.next ? ' can-scroll-next' : ''}`}
    >
      {overflow.prev && (
        <ScrollButton
          direction="prev"
          controls={id}
          label={label}
          buttonRef={prevBtn}
          onClick={() => scrollStrip(-1)}
        />
      )}
      <ul
        id={id}
        class="attachments"
        aria-label={label}
        ref={strip}
        onScroll={syncOverflow}
        onFocusIn={revealKeyboardFocus}
      >
        {children}
      </ul>
      {overflow.next && (
        <ScrollButton
          direction="next"
          controls={id}
          label={label}
          buttonRef={nextBtn}
          onClick={() => scrollStrip(1)}
        />
      )}
    </div>
  );
}

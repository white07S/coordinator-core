import { Moon, Sun } from "lucide-react";
import { useTheme } from "next-themes";
import { useEffect, useState } from "react";

const OPTIONS = [
  { value: "light", label: "Light", Icon: Sun },
  { value: "dark", label: "Dark", Icon: Moon },
] as const;

/**
 * Two icons, no words. The scheme follows the device until the person picks the other one, and
 * the icon of the scheme in effect is the marked one. Picking the device's own scheme goes back
 * to following the device.
 */
export function SchemeSwitch() {
  const { resolvedTheme, systemTheme, setTheme } = useTheme();
  // next-themes knows the scheme in effect only after mounting.
  const [mounted, setMounted] = useState(false);
  useEffect(() => setMounted(true), []);
  const current = mounted ? resolvedTheme : undefined;

  return (
    <div role="group" aria-label="Colour scheme" className="inline-flex gap-0.5 rounded-ctl bg-surface-2 p-[3px]">
      {OPTIONS.map(({ value, label, Icon }) => (
        <button
          key={value}
          type="button"
          aria-label={label}
          title={label}
          aria-pressed={current === value}
          onClick={() => setTheme(value === systemTheme ? "system" : value)}
          className="flex size-[calc(var(--ctl-h)-6px)] cursor-pointer items-center justify-center rounded-ctl text-fg-2 transition-[color,transform] duration-150 ease-out active:scale-[0.97] aria-pressed:bg-surface aria-pressed:text-fg aria-pressed:shadow-card"
        >
          <Icon size={14} strokeWidth={2} aria-hidden />
        </button>
      ))}
    </div>
  );
}

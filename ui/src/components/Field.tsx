// ui/src/components/Field.tsx — labeled input/select/textarea helpers.
//
// Every control is tied to its label (htmlFor/id; an id is generated when the
// caller gives neither `id` nor `name`) and to its hint / error text through
// aria-describedby, and flags aria-invalid while an error is shown.
import {
  forwardRef,
  useId,
  type InputHTMLAttributes,
  type ReactNode,
  type SelectHTMLAttributes,
  type TextareaHTMLAttributes,
} from "react";

interface FieldWrapProps {
  label?: ReactNode;
  hint?: ReactNode;
  error?: ReactNode;
  htmlFor?: string;
  /** id put on the hint/error line so the control can reference it */
  describedById?: string;
  children: ReactNode;
}

export function FieldWrap({ label, hint, error, htmlFor, describedById, children }: FieldWrapProps) {
  return (
    <div className="field">
      {label ? (
        <label className="field-label" htmlFor={htmlFor}>
          {label}
        </label>
      ) : null}
      {children}
      {error ? (
        <span className="field-error" id={describedById} role="alert">
          {error}
        </span>
      ) : hint ? (
        <span className="field-hint" id={describedById}>
          {hint}
        </span>
      ) : null}
    </div>
  );
}

/** Shared id + aria wiring for the three field flavours. */
function useFieldIds(id: string | undefined, name: string | undefined, hint: ReactNode, error: ReactNode) {
  const auto = useId();
  const fieldId = id || name || auto;
  const describedById = error || hint ? `${fieldId}-desc` : undefined;
  return { fieldId, describedById };
}

interface TextFieldProps extends InputHTMLAttributes<HTMLInputElement> {
  label?: ReactNode;
  hint?: ReactNode;
  error?: ReactNode;
  mono?: boolean;
}

export const TextField = forwardRef<HTMLInputElement, TextFieldProps>(function TextField(
  { label, hint, error, mono, id, className, ...rest },
  ref,
) {
  const { fieldId, describedById } = useFieldIds(id, rest.name, hint, error);
  return (
    <FieldWrap label={label} hint={hint} error={error} htmlFor={fieldId} describedById={describedById}>
      <input
        ref={ref}
        id={fieldId}
        className={`input${mono ? " input-mono" : ""}${className ? ` ${className}` : ""}`}
        aria-invalid={error ? true : undefined}
        aria-describedby={describedById}
        {...rest}
      />
    </FieldWrap>
  );
});

interface SelectFieldProps extends SelectHTMLAttributes<HTMLSelectElement> {
  label?: ReactNode;
  hint?: ReactNode;
  error?: ReactNode;
  children: ReactNode;
}

export function SelectField({ label, hint, error, id, children, ...rest }: SelectFieldProps) {
  const { fieldId, describedById } = useFieldIds(id, rest.name, hint, error);
  return (
    <FieldWrap label={label} hint={hint} error={error} htmlFor={fieldId} describedById={describedById}>
      <select
        id={fieldId}
        className="select"
        aria-invalid={error ? true : undefined}
        aria-describedby={describedById}
        {...rest}
      >
        {children}
      </select>
    </FieldWrap>
  );
}

interface TextAreaFieldProps extends TextareaHTMLAttributes<HTMLTextAreaElement> {
  label?: ReactNode;
  hint?: ReactNode;
  error?: ReactNode;
}

export function TextAreaField({ label, hint, error, id, ...rest }: TextAreaFieldProps) {
  const { fieldId, describedById } = useFieldIds(id, rest.name, hint, error);
  return (
    <FieldWrap label={label} hint={hint} error={error} htmlFor={fieldId} describedById={describedById}>
      <textarea
        id={fieldId}
        className="textarea"
        aria-invalid={error ? true : undefined}
        aria-describedby={describedById}
        {...rest}
      />
    </FieldWrap>
  );
}

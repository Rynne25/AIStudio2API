// keepSelected appends a currently selected filter value if it is no longer present in values.
export function keepSelected<T extends string>(values: T[], selected: string, all: string): T[] {
  return selected === all || (values as string[]).includes(selected)
    ? values
    : [...values, selected as T]
}

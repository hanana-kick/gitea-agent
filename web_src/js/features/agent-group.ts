import {initDropdown} from '../modules/dropdown.ts';
import {registerGlobalInitFunc} from '../modules/observer.ts';

export function initAgentGroupForm() {
  registerGlobalInitFunc('initAgentGroupForm', (form: HTMLFormElement) => {
    // member rows keep their own order: it is the fallback priority
    const list = form.querySelector<HTMLElement>('#group-members')!;
    const template = document.querySelector<HTMLTemplateElement>('#group-member-template')!;

    // a group holds what answers the same as it does, so only those members are offered. A dropdown
    // is built from its select once, so every row gets a new select from the row template.
    const syncMemberClasses = () => {
      const chosen = form.querySelector<HTMLInputElement>('input[name=class]:checked')!.value;
      const catalogue = template.content.querySelector('select')!;
      for (const holder of list.querySelectorAll('.tw-flex-1')) {
        const kept = holder.querySelector('select')?.value;
        const select = catalogue.cloneNode(true) as HTMLSelectElement;
        for (const option of Array.from(select.options)) {
          if (option.getAttribute('data-class') !== chosen) option.remove();
        }
        if (kept && Array.from(select.options).some((option) => option.value === kept)) select.value = kept;
        holder.replaceChildren(select);
        initDropdown(select);
      }
    };

    const addRow = () => {
      list.append(template.content.cloneNode(true));
      syncMemberClasses();
    };

    if (list.children.length) syncMemberClasses();
    else addRow();
    for (const input of form.querySelectorAll('input[name=class]')) {
      input.addEventListener('change', syncMemberClasses);
    }
    form.querySelector('#add-member')!.addEventListener('click', addRow);
    list.addEventListener('click', (e) => {
      const remove = (e.target as Element).closest('.js-remove-member');
      if (!remove) return;
      remove.closest('.group-member')!.remove();
      if (!list.children.length) addRow();
    });
  });
}

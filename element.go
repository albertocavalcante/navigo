package navigo

import (
	"context"
	"fmt"
	"time"

	cdpdom "github.com/albertocavalcante/navigo/cdp/proto/dom"
)

// Element is a node found in the page. Its methods fail once a navigation or
// reload replaces the page's document, and after Release. A node removed from
// its document, or left behind when only its iframe navigates, can still be
// read and changed, but takes no input. A removed file field still takes files.
type Element struct {
	page          *Page
	handle        *Handle
	nodeID        cdpdom.NodeID
	backendNodeID cdpdom.BackendNodeID
}

func (e *Element) Handle() *Handle {
	return e.handle
}

// NodeID returns the DOM node ID the element had when it was found. Chrome
// discards node IDs on the next query of the page, and elements found through
// a [Snapshot] may have none, so use [Element.BackendNodeID] to identify it.
func (e *Element) NodeID() int {
	return int(e.nodeID)
}

func (e *Element) BackendNodeID() int {
	return int(e.backendNodeID)
}

func (e *Element) Release(ctx context.Context) error {
	return e.handle.Release(ctx)
}

// objectID is how element methods name their node to CDP. The object belongs to
// the element's document, so Chrome refuses it once that document is replaced,
// within the same command that would act on it. A backend node ID would still
// reach the old node, and input computed from it would land on the new page.
func (e *Element) objectID() (cdpdom.RemoteObjectID, error) {
	objectID, err := e.handle.ensureUsable()
	return cdpdom.RemoteObjectID(objectID), err
}

// withNodeID runs use with a current node ID for the element, for the CDP
// methods that accept no other reference.
func (e *Element) withNodeID(ctx context.Context, use func(cdpdom.NodeID) error) error {
	objectID, err := e.objectID()
	if err != nil {
		return err
	}

	unlock, err := e.page.lockNodeIDs(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	// Chrome only hands out node IDs for a document the client has asked for.
	if _, err = e.page.documentNodeID(ctx); err != nil {
		return err
	}

	result, err := cdpdom.RequestNode(objectID).Do(ctx, e.page.session)
	if err != nil {
		return err
	}
	if result.NodeID == 0 {
		return fmt.Errorf("element is no longer in the page's document: %w", ErrStaleReference)
	}

	return use(result.NodeID)
}

// releaseElements releases elements that will not be returned to the caller. It
// is best effort: there is already an error to report, and ctx may be done.
func releaseElements(ctx context.Context, elements []*Element) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	for _, element := range elements {
		_ = element.Release(ctx)
	}
}

func (e *Element) Attributes(ctx context.Context) (map[string]string, error) {
	var result *cdpdom.GetAttributesResult
	err := e.withNodeID(ctx, func(nodeID cdpdom.NodeID) (err error) {
		result, err = cdpdom.GetAttributes(nodeID).Do(ctx, e.page.session)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("get element attributes: %w", err)
	}

	attributes := make(map[string]string, len(result.Attributes)/2)
	for i := 0; i+1 < len(result.Attributes); i += 2 {
		attributes[result.Attributes[i]] = result.Attributes[i+1]
	}

	return attributes, nil
}

func (e *Element) Attribute(ctx context.Context, name string) (string, bool, error) {
	attributes, err := e.Attributes(ctx)
	if err != nil {
		return "", false, err
	}

	value, ok := attributes[name]
	return value, ok, nil
}

func (e *Element) Describe(ctx context.Context) (*cdpdom.Node, error) {
	objectID, err := e.objectID()
	if err != nil {
		return nil, fmt.Errorf("describe element: %w", err)
	}

	result, err := cdpdom.DescribeNode().WithObjectID(objectID).Do(ctx, e.page.session)
	if err != nil {
		return nil, fmt.Errorf("describe element: %w", err)
	}

	return &result.Node, nil
}

func (e *Element) OuterHTML(ctx context.Context) (string, error) {
	objectID, err := e.objectID()
	if err != nil {
		return "", fmt.Errorf("get element outer HTML: %w", err)
	}

	result, err := cdpdom.GetOuterHTML().WithObjectID(objectID).Do(ctx, e.page.session)
	if err != nil {
		return "", fmt.Errorf("get element outer HTML: %w", err)
	}

	return result.OuterHTML, nil
}

func (e *Element) InnerHTML(ctx context.Context) (string, error) {
	value, err := e.handle.CallFunction(ctx, "function() { return this.innerHTML; }")
	if err != nil {
		return "", fmt.Errorf("get element inner HTML: %w", err)
	}

	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("get element inner HTML: unexpected result type %T", value)
	}

	return text, nil
}

func (e *Element) TextContent(ctx context.Context) (string, error) {
	value, err := e.handle.CallFunction(ctx, "function() { return this.textContent; }")
	if err != nil {
		return "", fmt.Errorf("get element text content: %w", err)
	}

	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("get element text content: unexpected result type %T", value)
	}

	return text, nil
}

func (e *Element) InnerText(ctx context.Context) (string, error) {
	value, err := e.handle.CallFunction(ctx, "function() { return this.innerText; }")
	if err != nil {
		return "", fmt.Errorf("get element inner text: %w", err)
	}

	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("get element inner text: unexpected result type %T", value)
	}

	return text, nil
}

func (e *Element) IsVisible(ctx context.Context) (bool, error) {
	value, err := e.handle.CallFunction(ctx, `function() {
		const style = this.ownerDocument && this.ownerDocument.defaultView ? this.ownerDocument.defaultView.getComputedStyle(this) : null;
		if (!style) {
			return false;
		}
		if (style.visibility === "hidden" || style.display === "none") {
			return false;
		}
		const rect = this.getBoundingClientRect();
		return rect.width > 0 && rect.height > 0;
	}`)
	if err != nil {
		return false, fmt.Errorf("check element visibility: %w", err)
	}

	visible, ok := value.(bool)
	if !ok {
		return false, fmt.Errorf("check element visibility: unexpected result type %T", value)
	}

	return visible, nil
}

func (e *Element) IsEnabled(ctx context.Context) (bool, error) {
	value, err := e.handle.CallFunction(ctx, `function() {
		return !("disabled" in this) || this.disabled === false;
	}`)
	if err != nil {
		return false, fmt.Errorf("check element enabled: %w", err)
	}

	enabled, ok := value.(bool)
	if !ok {
		return false, fmt.Errorf("check element enabled: unexpected result type %T", value)
	}

	return enabled, nil
}

func (e *Element) IsEditable(ctx context.Context) (bool, error) {
	value, err := e.handle.CallFunction(ctx, `function() {
		if (this.isContentEditable) {
			return true;
		}
		if (this.ownerDocument && this.ownerDocument.activeElement === this && this.readOnly === false && "value" in this) {
			return true;
		}
		return this.readOnly === false && ("value" in this || typeof this.select === "function");
	}`)
	if err != nil {
		return false, fmt.Errorf("check element editable: %w", err)
	}

	editable, ok := value.(bool)
	if !ok {
		return false, fmt.Errorf("check element editable: unexpected result type %T", value)
	}

	return editable, nil
}

func (e *Element) SetAttribute(ctx context.Context, name string, value string) error {
	err := e.withNodeID(ctx, func(nodeID cdpdom.NodeID) error {
		return cdpdom.SetAttributeValue(nodeID, name, value).Do(ctx, e.page.session)
	})
	if err != nil {
		return fmt.Errorf("set element attribute: %w", err)
	}

	return nil
}

func (e *Element) Focus(ctx context.Context) error {
	objectID, err := e.objectID()
	if err != nil {
		return fmt.Errorf("focus element: %w", err)
	}

	if err := cdpdom.Focus().WithObjectID(objectID).Do(ctx, e.page.session); err != nil {
		return fmt.Errorf("focus element: %w", err)
	}

	return nil
}

func (e *Element) ScrollIntoView(ctx context.Context) error {
	objectID, err := e.objectID()
	if err != nil {
		return fmt.Errorf("scroll element into view: %w", err)
	}

	if err := cdpdom.ScrollIntoViewIfNeeded().WithObjectID(objectID).Do(ctx, e.page.session); err != nil {
		return fmt.Errorf("scroll element into view: %w", err)
	}

	return nil
}

// Click scrolls the element into view and clicks its center. The click itself
// goes to that point of the page, so a navigation that commits between reading
// the position and dispatching the click sends it to the new document.
func (e *Element) Click(ctx context.Context) error {
	if err := e.ScrollIntoView(ctx); err != nil {
		return err
	}

	objectID, err := e.objectID()
	if err != nil {
		return fmt.Errorf("click element: %w", err)
	}

	x, y, err := clickPointForNode(ctx, e.page.session, objectID)
	if err != nil {
		return fmt.Errorf("click element: %w", err)
	}

	if err := dispatchMouseClick(ctx, e.page.session, x, y); err != nil {
		return fmt.Errorf("click element: %w", err)
	}

	return nil
}

// Type focuses the element and types. Like Fill and Press, it sends keys to
// whatever has focus, so a navigation that commits after the focus step sends
// them to the new document.
func (e *Element) Type(ctx context.Context, text string) error {
	if err := e.Focus(ctx); err != nil {
		return err
	}

	if err := e.page.Keyboard().Type(ctx, text); err != nil {
		return fmt.Errorf("type into element: %w", err)
	}

	return nil
}

func (e *Element) Fill(ctx context.Context, text string) error {
	if err := e.Focus(ctx); err != nil {
		return err
	}

	selected, err := e.selectEditableText(ctx)
	if err != nil {
		return err
	}
	if selected {
		if err := e.page.Keyboard().Press(ctx, "Backspace"); err != nil {
			return fmt.Errorf("fill element: clear selected text: %w", err)
		}
	}

	if err := e.page.Keyboard().Type(ctx, text); err != nil {
		return fmt.Errorf("fill element: %w", err)
	}

	return nil
}

func (e *Element) Press(ctx context.Context, key string) error {
	if err := e.Focus(ctx); err != nil {
		return err
	}

	if err := e.page.Keyboard().Press(ctx, key); err != nil {
		return fmt.Errorf("press element key: %w", err)
	}

	return nil
}

func (e *Element) selectEditableText(ctx context.Context) (bool, error) {
	value, err := e.handle.CallFunction(ctx, `function() {
		if (typeof this.select === "function") {
			this.select();
			return true;
		}
		if (this.isContentEditable) {
			const selection = this.ownerDocument && this.ownerDocument.getSelection ? this.ownerDocument.getSelection() : null;
			if (!selection) {
				return false;
			}
			const range = this.ownerDocument.createRange();
			range.selectNodeContents(this);
			selection.removeAllRanges();
			selection.addRange(range);
			return true;
		}
		return false;
	}`)
	if err != nil {
		return false, fmt.Errorf("fill element: select existing text: %w", err)
	}

	selected, ok := value.(bool)
	if !ok {
		return false, fmt.Errorf("fill element: unexpected select result type %T", value)
	}

	return selected, nil
}

func (e *Element) QuerySelector(ctx context.Context, selector string) (*Element, error) {
	var element *Element
	err := e.withNodeID(ctx, func(nodeID cdpdom.NodeID) error {
		result, err := cdpdom.QuerySelector(nodeID, selector).Do(ctx, e.page.session)
		if err != nil || result.NodeID == 0 {
			return err
		}

		element, err = e.page.resolveNodeIDToElement(ctx, result.NodeID)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("query element selector: %w", err)
	}

	return element, nil
}

func (e *Element) QuerySelectorAll(ctx context.Context, selector string) ([]*Element, error) {
	var elements []*Element
	err := e.withNodeID(ctx, func(nodeID cdpdom.NodeID) error {
		result, err := cdpdom.QuerySelectorAll(nodeID, selector).Do(ctx, e.page.session)
		if err != nil {
			return err
		}

		elements = make([]*Element, 0, len(result.NodeIDs))
		for _, childID := range result.NodeIDs {
			element, err := e.page.resolveNodeIDToElement(ctx, childID)
			if err != nil {
				releaseElements(ctx, elements)
				return err
			}
			elements = append(elements, element)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("query element selector all: %w", err)
	}

	return elements, nil
}

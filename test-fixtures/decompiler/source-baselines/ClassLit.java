import java.lang.Class;
import java.lang.Integer;
import java.lang.String;

public class ClassLit {

  Class ref() {
    return ClassLit.class;
  }

  Class str() {
    return String.class;
  }

  Class prim() {
    return Integer.TYPE;
  }

  Class arr() {
    return String[].class;
  }
}
